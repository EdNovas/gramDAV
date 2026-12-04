package content

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"sync"
	"time"

	"gramdav/internal/channel"
	"gramdav/internal/encryption"
	"gramdav/internal/integrity"
	"gramdav/internal/schedule"
	"gramdav/internal/telegram"
	"gramdav/internal/tree"
	"gramdav/internal/worker"
)

// maxRefreshes is how many times a read fetches a message again because its
// file reference expired, before it gives up (gotd's downloader uses 3 too).
const maxRefreshes = 3

// maxAttempts is how many requests for one block may be in flight at once:
// the first one and its resends. It is also how often a block is requested
// again after short reads (ErrShortRead) before the read fails.
const maxAttempts = 3

// Defaults of the read options (spec: 读取).
const (
	DefaultReadAhead   = 8
	DefaultResendAfter = 3 * time.Second
)

// File is a file opened for reading.
type File struct {
	s        *Store
	layout   tree.Layout
	channels map[int64]channel.Channel
	// key decrypts FormatEncrypted content; nil for FormatPlain.
	key *encryption.FileKey
}

// Open opens the file n for reading. It reads the content in the format
// the content records. A damaged file (one with a lost slice) cannot be
// opened: Open fails with ErrSliceLost.
func (s *Store) Open(ctx context.Context, n tree.Node) (*File, error) {
	l, err := s.o.Tree.Layout(ctx, n)
	if err != nil {
		return nil, err
	}
	if lost := l.LostSlices(); len(lost) > 0 {
		return nil, fmt.Errorf("the file is damaged: slice %d of %d: %w", lost[0]+1, len(l.Slices), ErrSliceLost)
	}
	f := &File{s: s, layout: l}
	if len(l.Slices) == 0 {
		return f, nil
	}
	switch l.Format {
	case tree.FormatPlain:
	case tree.FormatEncrypted:
		if f.key, err = encryption.OpenFileKey(s.o.Key, l.FileKey); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("content of unknown format %d", l.Format)
	}
	if f.channels, err = channel.ByID(ctx, s.o.Pool); err != nil {
		return nil, err
	}
	return f, nil
}

// Size is the file's size in bytes.
func (f *File) Size() int64 { return f.layout.Size }

// Reader returns a reader of length bytes of the file starting at off: a
// read stream. It fetches the blocks the range needs ahead of the reading,
// Options.ReadAhead at once, and delivers them in order. A block request
// that takes longer than Options.ResendAfter is sent again, and the first
// answer wins.
//
// It fails with ErrSliceLost when a slice is gone, with an error wrapping
// encryption.ErrCorrupt when an encrypted segment does not authenticate
// (before returning any of its bytes), and with Telegram's error (such as a
// *telegram.FloodWaitError) when Telegram refuses.
//
// The blocks come from the Workers of a read stream (schedule.ReadStream):
// one at a time, which the scheduler replaces at once when Telegram tells
// it to wait, or, with Options.MultiWorkerReads, every one that can serve
// the stream, taking turns. A new stream waits up to Options.Wait for a
// Worker that serves fewer than its read_streams (then ErrNoWorkerFree).
//
// Close the Reader when done: that cancels the requests still in flight and
// frees its Workers. It is closed when ctx ends, too.
func (f *File) Reader(ctx context.Context, off, length int64) *Reader {
	r := &Reader{f: f, pos: off, end: min(off+length, f.layout.Size), docs: map[docKey]*docEntry{}}
	r.ctx, r.stop = context.WithCancel(ctx)
	if r.pos < r.end {
		r.next, r.last, r.more = f.blockAt(r.pos), f.lastBlock(r.end), true
	}
	return r
}

// Reader reads a range of a File. Read and WriteTo must not be called
// concurrently.
type Reader struct {
	f        *File
	ctx      context.Context
	stop     context.CancelFunc
	pos, end int64
	buf      []byte

	// window holds the blocks being fetched ahead, in order, starting with
	// the one being read.
	window []*fetch
	// next is the next block to fetch, if more; last is the range's last.
	next, last blockKey
	more       bool
	// fetched counts the blocks fetched so far.
	fetched int

	// stream holds the Workers that fetch the blocks, once the first is
	// needed.
	stream *schedule.ReadStream

	mu sync.Mutex
	// docs caches the documents of the messages read so far, as each
	// Worker sees them.
	docs map[docKey]*docEntry
}

// blockKey names a block: the aligned telegram.MaxGetFileLimit bytes at
// off of slice's document.
type blockKey struct {
	slice int
	off   int64
}

func (k blockKey) before(o blockKey) bool {
	return k.slice < o.slice || k.slice == o.slice && k.off < o.off
}

// fetch is a block being fetched.
type fetch struct {
	key  blockKey
	stop context.CancelFunc
	done chan struct{}
	data []byte
	err  error
}

func (r *Reader) Read(p []byte) (int, error) {
	if len(r.buf) == 0 {
		if r.pos >= r.end {
			r.Close()
			return 0, io.EOF
		}
		b, err := r.block(r.pos, r.end)
		if err != nil {
			return 0, err
		}
		r.buf = b
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	r.pos += int64(n)
	return n, nil
}

// WriteTo writes the rest of the range to w block by block.
func (r *Reader) WriteTo(w io.Writer) (int64, error) {
	var total int64
	for {
		if len(r.buf) == 0 {
			if r.pos >= r.end {
				r.Close()
				return total, nil
			}
			b, err := r.block(r.pos, r.end)
			if err != nil {
				return total, err
			}
			r.buf = b
		}
		n, err := w.Write(r.buf)
		total += int64(n)
		r.pos += int64(n)
		r.buf = r.buf[n:]
		if err != nil {
			return total, err
		}
	}
}

// Close cancels the requests still in flight. Reading afterwards fails.
func (r *Reader) Close() error {
	r.stop()
	return nil
}

// block returns the file's bytes from pos up to at most end, as far as one
// block of the slice holding pos reaches (unencrypted), or as far as the
// encryption segment holding pos reaches (encrypted).
func (r *Reader) block(pos, end int64) ([]byte, error) {
	f := r.f
	i := f.sliceAt(pos)
	if f.key != nil {
		return r.segment(i, pos, end)
	}
	sl := f.layout.Slices[i]
	inSlice := pos - sl.Offset
	blockOff := inSlice / telegram.MaxGetFileLimit * telegram.MaxGetFileLimit
	data, err := r.stored(blockKey{i, blockOff})
	if err != nil {
		return nil, err
	}
	return data[inSlice-blockOff : min(int64(len(data)), end-sl.Offset-blockOff)], nil
}

// segment returns the file's bytes from pos up to at most end, as far as
// the encryption segment holding pos reaches, from slice i. It takes the
// blocks that hold the segment (one or two) and decrypts only that segment.
// A segment that fails authentication is an error wrapping
// encryption.ErrCorrupt: none of its bytes are returned.
func (r *Reader) segment(i int, pos, end int64) ([]byte, error) {
	f := r.f
	segOff, from, to := f.segmentAt(i, pos)
	var stored []byte
	for b := from / telegram.MaxGetFileLimit * telegram.MaxGetFileLimit; b < to; b += telegram.MaxGetFileLimit {
		data, err := r.stored(blockKey{i, b})
		if err != nil {
			return nil, err
		}
		stored = append(stored, data[max(from-b, 0):min(to-b, int64(len(data)))]...)
	}
	plain, err := f.key.Decrypt(nil, segOff/encryption.SegmentSize, stored)
	if err != nil {
		return nil, fmt.Errorf("slice %d: %w", i, err)
	}
	return plain[pos-segOff : min(int64(len(plain)), end-segOff)], nil
}

// sliceAt returns the index of the slice holding file offset pos.
func (f *File) sliceAt(pos int64) int {
	s := f.layout.Slices
	return sort.Search(len(s), func(i int) bool { return s[i].Offset+s[i].Size > pos })
}

// storedSize is the size of slice i's document.
func (f *File) storedSize(i int) int64 {
	if f.key != nil {
		return encryption.StoredSize(f.layout.Slices[i].Size)
	}
	return f.layout.Slices[i].Size
}

// segmentAt returns the file offset of the encryption segment that holds
// file offset pos in slice i, and where the segment is in the slice's
// document: from its first stored byte up to, not including, to.
func (f *File) segmentAt(i int, pos int64) (segOff, from, to int64) {
	sl := f.layout.Slices[i]
	k := (pos - sl.Offset) / encryption.SegmentSize // the segment's number in the slice
	segOff = sl.Offset + k*encryption.SegmentSize
	from = k * encryption.StoredSegmentSize
	return segOff, from, from + encryption.StoredSize(min(encryption.SegmentSize, sl.Offset+sl.Size-segOff))
}

// storedAt returns the slice holding file offset pos, and the offsets in its
// document of the first and last stored byte that reading pos needs: pos
// itself, or the encryption segment holding it.
func (f *File) storedAt(pos int64) (i int, first, last int64) {
	i = f.sliceAt(pos)
	if f.key == nil {
		off := pos - f.layout.Slices[i].Offset
		return i, off, off
	}
	_, first, to := f.segmentAt(i, pos)
	return i, first, to - 1
}

// blockAt is the first block reading from pos needs.
func (f *File) blockAt(pos int64) blockKey {
	i, first, _ := f.storedAt(pos)
	return blockKey{i, first / telegram.MaxGetFileLimit * telegram.MaxGetFileLimit}
}

// lastBlock is the last block reading up to end needs.
func (f *File) lastBlock(end int64) blockKey {
	i, _, last := f.storedAt(end - 1)
	return blockKey{i, last / telegram.MaxGetFileLimit * telegram.MaxGetFileLimit}
}

// after is the block that follows k.
func (f *File) after(k blockKey) blockKey {
	if k.off+telegram.MaxGetFileLimit < f.storedSize(k.slice) {
		return blockKey{k.slice, k.off + telegram.MaxGetFileLimit}
	}
	return blockKey{k.slice + 1, 0}
}

// stored returns block k. Blocks are taken in order: the blocks before k
// are dropped from the window, and the window is filled up to
// Options.ReadAhead blocks from k on.
func (r *Reader) stored(k blockKey) ([]byte, error) {
	for len(r.window) > 0 && r.window[0].key.before(k) {
		r.window[0].stop()
		r.window = r.window[1:]
	}
	if len(r.window) == 0 || r.window[0].key != k {
		for _, fe := range r.window {
			fe.stop()
		}
		r.window, r.next, r.more = nil, k, true
	}
	if r.stream == nil {
		if err := r.open(k); err != nil {
			return nil, err
		}
	}
	for r.more && len(r.window) < r.f.s.o.ReadAhead {
		r.window = append(r.window, r.start(r.next))
		if r.next == r.last {
			r.more = false
		} else {
			r.next = r.f.after(r.next)
		}
	}
	fe := r.window[0]
	select {
	case <-fe.done:
		return fe.data, fe.err
	case <-r.ctx.Done():
		return nil, r.ctx.Err()
	}
}

// start starts fetching block k.
func (r *Reader) start(k blockKey) *fetch {
	ctx, stop := context.WithCancel(r.ctx)
	fe := &fetch{key: k, stop: stop, done: make(chan struct{})}
	n := r.fetched
	r.fetched++
	go func() {
		defer stop()
		fe.data, fe.err = r.fetch(ctx, n, k)
		close(fe.done)
	}()
	return fe
}

// fetch fetches block k, the nth block of the stream. A request that has
// not been answered after Options.ResendAfter is sent again, up to
// maxAttempts at once; the first answer wins and the others are cancelled.
func (r *Reader) fetch(ctx context.Context, n int, k blockKey) ([]byte, error) {
	start := time.Now()
	var b BlockRead
	data, err := r.fetchBlock(ctx, n, k, &b)
	if observe := r.f.s.o.OnBlockRead; observe != nil && ctx.Err() == nil {
		b.Took, b.Err = time.Since(start), err
		observe(b)
	}
	return data, err
}

// BlockRead tells Options.OnBlockRead about one block a read fetched (or
// failed to), for metrics.
type BlockRead struct {
	// Took is the time from the block's first request to its answer: the
	// read latency of a 1 MiB block.
	Took time.Duration
	// Resends is how often the block was requested again because no answer
	// came within Options.ResendAfter.
	Resends int
	// Switches is how often it was requested again with another Worker
	// because Telegram told one to wait (flood wait).
	Switches int
	// Err is why the block could not be fetched; nil if it was.
	Err error
}

func (r *Reader) fetchBlock(ctx context.Context, n int, k blockKey, b *BlockRead) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		w    *worker.Worker
		data []byte
		err  error
	}
	results := make(chan result)
	var (
		inFlight []*worker.Worker
		short    int // short reads so far
	)
	send := func(avoid ...*worker.Worker) error {
		w, err := r.worker(ctx, n, append(avoid, inFlight...))
		if err != nil {
			return err
		}
		inFlight = append(inFlight, w)
		go func() {
			data, err := r.attempt(ctx, w, k)
			select {
			case results <- result{w, data, err}:
			case <-ctx.Done():
			}
		}()
		return nil
	}
	if err := send(); err != nil {
		return nil, err
	}
	resend := time.NewTicker(r.f.s.o.ResendAfter)
	defer resend.Stop()
	for {
		select {
		case res := <-results:
			inFlight = slices.Delete(inFlight, slices.Index(inFlight, res.w), slices.Index(inFlight, res.w)+1)
			if res.err == nil {
				return res.data, nil
			}
			if _, flood := telegram.AsFloodWait(res.err); flood {
				// The Worker gets no reads now: send it again at once
				// with another one, or fail if every one waits too long.
				b.Switches++
				if err := send(); err != nil && len(inFlight) == 0 {
					return nil, err
				}
				continue
			}
			if errors.Is(res.err, ErrShortRead) && short < maxAttempts {
				// Telegram still holds the whole document: ask again,
				// another Worker if the stream has one.
				short++
				if err := send(res.w); err != nil && len(inFlight) == 0 {
					return nil, err
				}
				continue
			}
			if len(inFlight) == 0 {
				return nil, res.err
			}
		case <-resend.C:
			// On failure, wait for the requests in flight.
			if len(inFlight) < maxAttempts && send() == nil {
				b.Resends++
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// attempt fetches block k with w, from the first location of its slice that
// still exists. When Telegram returns fewer bytes than the block holds, it
// fails with ErrSliceLost if the document is no longer what the slice
// stored, else with ErrShortRead.
func (r *Reader) attempt(ctx context.Context, w *worker.Worker, k blockKey) ([]byte, error) {
	sl := r.f.layout.Slices[k.slice]
	var errs []error
	for _, loc := range sl.Locations {
		data, err := r.getFileAt(ctx, w, loc, k)
		if err == nil {
			return data, nil
		}
		errs = append(errs, fmt.Errorf("slice %d: %w", k.slice, err))
		if !errors.Is(err, ErrSliceLost) {
			break
		}
	}
	return nil, errors.Join(errs...)
}

// getFileAt fetches block k with w from the message at loc.
func (r *Reader) getFileAt(ctx context.Context, w *worker.Worker, loc tree.Location, k blockKey) ([]byte, error) {
	c, ok := r.f.channels[loc.ChannelID]
	if !ok {
		return nil, fmt.Errorf("storage channel %d is unknown", loc.ChannelID)
	}
	tc, ok := c.For(w.ID)
	if !ok {
		return nil, fmt.Errorf("Worker %s is not a member of storage channel %q", w.Name, c.Title)
	}
	for refreshes := 0; ; refreshes++ {
		doc, err := r.document(ctx, w, tc, loc)
		if err != nil {
			return nil, err
		}
		data, err := w.Client().GetFile(ctx, doc, k.off, telegram.MaxGetFileLimit)
		if errors.Is(err, telegram.ErrFileReferenceExpired) && refreshes < maxRefreshes {
			r.forget(w, loc, doc)
			continue
		}
		if err != nil {
			r.f.s.floodWaited(w, err)
			return nil, fmt.Errorf("Worker %s: read message %d of channel %q: %w", w.Name, loc.MessageID, c.Title, err)
		}
		want := min(telegram.MaxGetFileLimit, r.f.storedSize(k.slice)-k.off)
		if int64(len(data)) < want {
			return nil, r.shortRead(ctx, w, tc, loc, doc, k.slice,
				fmt.Sprintf("Telegram returned %d bytes at offset %d, want %d", len(data), k.off, want))
		}
		return data[:want], nil
	}
}

// shortRead finds out why Telegram returned fewer bytes of doc, the
// document of slice i's message at loc as w sees it, than a block holds
// (what): it fetches the message again. If the message is gone, or its
// document is no longer as large as the slice stored, the slice is lost
// there: it records that and returns ErrSliceLost. Otherwise the document
// is whole, and it returns ErrShortRead: the block is asked for again.
func (r *Reader) shortRead(ctx context.Context, w *worker.Worker, tc telegram.Channel, loc tree.Location, doc telegram.Document, i int, what string) error {
	r.forget(w, loc, doc)
	fresh, err := r.document(ctx, w, tc, loc) // marks it lost if it is gone
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	c := r.f.channels[loc.ChannelID]
	if want := r.f.storedSize(i); fresh.Size != want {
		r.f.s.markLost(ctx, loc, c.Title)
		return fmt.Errorf("%s; message %d of channel %q holds %d bytes, want %d: %w", what, loc.MessageID, c.Title, fresh.Size, want, ErrSliceLost)
	}
	return fmt.Errorf("%s from message %d of channel %q: %w", what, loc.MessageID, c.Title, ErrShortRead)
}

// open starts the read stream: the scheduler picks the Worker that fetches
// its blocks, from the channel of the slice at k. The stream ends with the
// Reader.
func (r *Reader) open(k blockKey) error {
	id := r.f.layout.Slices[k.slice].Locations[0].ChannelID
	c, ok := r.f.channels[id]
	if !ok {
		return fmt.Errorf("storage channel %d is unknown", id)
	}
	rs, err := r.f.s.o.Schedule.ReadStream(r.ctx, c, r.f.s.o.Wait)
	if err != nil {
		return err
	}
	r.stream = rs
	context.AfterFunc(r.ctx, rs.Close)
	return nil
}

// worker returns the Worker to fetch the stream's nth block with, from
// those the stream holds: one, which the scheduler replaces once it is
// flood-waited (a flood-waited Worker gets no reads), or, with
// Options.MultiWorkerReads, every one it can get, taking turns. One that
// avoid does not list comes first: a resend goes to another Worker if the
// stream has one.
func (r *Reader) worker(ctx context.Context, n int, avoid []*worker.Worker) (*worker.Worker, error) {
	if r.f.s.o.MultiWorkerReads {
		r.stream.Widen()
	}
	ws, err := r.stream.Workers(ctx)
	if err != nil {
		return nil, err
	}
	for i := range ws {
		if w := ws[(n+i)%len(ws)]; !slices.Contains(avoid, w) {
			return w, nil
		}
	}
	return ws[n%len(ws)], nil
}

// floodWaited tells the scheduler when err is a flood wait of w's.
func (s *Store) floodWaited(w *worker.Worker, err error) {
	if f, ok := telegram.AsFloodWait(err); ok {
		s.o.Schedule.FloodWait(w, f)
	}
}

// markLost records that the message at loc is gone, which makes its file
// damaged (ticket 09), even if the client has gone away meanwhile.
func (s *Store) markLost(ctx context.Context, loc tree.Location, channelTitle string) {
	s.o.Log.Warn("slice message gone from its storage channel; its file is damaged (see `gramdav damaged`)",
		"channel", channelTitle, "message", loc.MessageID)
	if err := integrity.MarkLost(context.WithoutCancel(ctx), s.o.Pool, loc); err != nil {
		s.o.Log.Error("recording a lost slice failed", "err", err)
	}
}

// docKey names a message as one Worker sees it.
type docKey struct {
	worker int64
	loc    tree.Location
}

// docEntry is a message's document as one Worker sees it, once ready is
// closed.
type docEntry struct {
	ready chan struct{}
	doc   telegram.Document
	err   error
}

// document returns the document of the message at loc as w sees it. It
// fetches the message unless it is cached; requests for the same message
// wait for one fetch.
func (r *Reader) document(ctx context.Context, w *worker.Worker, tc telegram.Channel, loc tree.Location) (telegram.Document, error) {
	k := docKey{w.ID, loc}
	r.mu.Lock()
	e := r.docs[k]
	if e == nil {
		e = &docEntry{ready: make(chan struct{})}
		r.docs[k] = e
		r.mu.Unlock()
		// The stream's context, not the request's: requests that wait for
		// this fetch outlive a request that is cancelled.
		e.doc, e.err = r.fetchDocument(r.ctx, w, tc, loc)
		if e.err != nil {
			r.mu.Lock()
			delete(r.docs, k)
			r.mu.Unlock()
		}
		close(e.ready)
	} else {
		r.mu.Unlock()
	}
	select {
	case <-e.ready:
		return e.doc, e.err
	case <-ctx.Done():
		return telegram.Document{}, ctx.Err()
	}
}

// forget drops the cached document doc of the message at loc as w sees it,
// whose file reference expired, unless it was fetched again meanwhile.
func (r *Reader) forget(w *worker.Worker, loc tree.Location, doc telegram.Document) {
	k := docKey{w.ID, loc}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.docs[k]; e != nil {
		select {
		case <-e.ready:
			if bytes.Equal(e.doc.FileReference, doc.FileReference) {
				delete(r.docs, k)
			}
		default:
		}
	}
}

// fetchDocument fetches the message at loc with w and returns its document.
// A message that is gone makes its file damaged: ErrSliceLost.
func (r *Reader) fetchDocument(ctx context.Context, w *worker.Worker, tc telegram.Channel, loc tree.Location) (telegram.Document, error) {
	title := r.f.channels[loc.ChannelID].Title
	msgs, err := w.Client().GetMessages(ctx, tc, []int{loc.MessageID})
	if err != nil {
		r.f.s.floodWaited(w, err)
		return telegram.Document{}, fmt.Errorf("Worker %s: fetch message %d of channel %q: %w", w.Name, loc.MessageID, title, err)
	}
	if len(msgs) != 1 || msgs[0].Document == nil {
		r.f.s.markLost(ctx, loc, title)
		return telegram.Document{}, fmt.Errorf("message %d of channel %q: %w", loc.MessageID, title, ErrSliceLost)
	}
	return *msgs[0].Document, nil
}
