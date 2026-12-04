package content

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"sort"
	"time"

	"gramdav/internal/channel"
	"gramdav/internal/encryption"
	"gramdav/internal/integrity"
	"gramdav/internal/telegram"
	"gramdav/internal/tree"
	"gramdav/internal/worker"
)

// maxRefreshes is how many times a read fetches a message again because its
// file reference expired, before it gives up (gotd's downloader uses 3 too).
const maxRefreshes = 3

// File is a file opened for reading. It is not safe for concurrent use.
type File struct {
	s        *Store
	layout   tree.Layout
	channels map[int64]channel.Channel
	// readers holds the Worker reading each channel, chosen on first use.
	readers map[int64]*worker.Worker
	// docs caches the documents of the messages read so far, as the
	// channel's reader sees them.
	docs map[tree.Location]telegram.Document
	// key decrypts FormatEncrypted content; nil for FormatPlain.
	key *encryption.FileKey
	// last is the block fetched last, which the next encrypted segment
	// may need again.
	last struct {
		slice int
		off   int64
		data  []byte
	}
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
	f := &File{s: s, layout: l, readers: map[int64]*worker.Worker{}, docs: map[tree.Location]telegram.Document{}}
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

// Reader returns a reader of length bytes of the file starting at off. It
// fetches the bytes block by block as they are read. It fails with
// ErrSliceLost when a slice is gone, with an error wrapping
// encryption.ErrCorrupt when an encrypted segment does not authenticate
// (before returning any of its bytes), and with Telegram's error (such as a
// *telegram.FloodWaitError) when Telegram refuses.
//
// TODO(07): read ahead, resend slow requests, switch Workers on flood waits.
func (f *File) Reader(ctx context.Context, off, length int64) *Reader {
	return &Reader{f: f, ctx: ctx, pos: off, end: min(off+length, f.layout.Size)}
}

// Reader reads a range of a File.
type Reader struct {
	f        *File
	ctx      context.Context
	pos, end int64
	buf      []byte
}

func (r *Reader) Read(p []byte) (int, error) {
	if len(r.buf) == 0 {
		if r.pos >= r.end {
			return 0, io.EOF
		}
		b, err := r.f.block(r.ctx, r.pos, r.end)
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
				return total, nil
			}
			b, err := r.f.block(r.ctx, r.pos, r.end)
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

// block returns the file's bytes from pos up to at most end, as far as one
// block of the slice holding pos reaches (unencrypted), or as far as the
// encryption segment holding pos reaches (encrypted).
func (f *File) block(ctx context.Context, pos, end int64) ([]byte, error) {
	slices := f.layout.Slices
	i := sort.Search(len(slices), func(i int) bool { return slices[i].Offset+slices[i].Size > pos })
	if i == len(slices) {
		return nil, io.EOF
	}
	if f.key != nil {
		return f.segment(ctx, i, pos, end)
	}
	sl := slices[i]
	inSlice := pos - sl.Offset
	blockOff := inSlice / telegram.MaxGetFileLimit * telegram.MaxGetFileLimit
	data, err := f.storedBlock(ctx, i, blockOff)
	if err != nil {
		return nil, err
	}
	return data[inSlice-blockOff : min(int64(len(data)), end-sl.Offset-blockOff)], nil
}

// segment returns the file's bytes from pos up to at most end, as far as
// the encryption segment holding pos reaches, from slice i. It fetches the
// blocks that hold the segment (one or two) and decrypts only that segment.
// A segment that fails authentication is an error wrapping
// encryption.ErrCorrupt: none of its bytes are returned.
func (f *File) segment(ctx context.Context, i int, pos, end int64) ([]byte, error) {
	sl := f.layout.Slices[i]
	k := (pos - sl.Offset) / encryption.SegmentSize // the segment's number in the slice
	segOff := sl.Offset + k*encryption.SegmentSize  // its file offset
	from := k * encryption.StoredSegmentSize        // its offset in the document
	to := from + encryption.StoredSize(min(encryption.SegmentSize, sl.Offset+sl.Size-segOff))
	var stored []byte
	for b := from / telegram.MaxGetFileLimit * telegram.MaxGetFileLimit; b < to; b += telegram.MaxGetFileLimit {
		data, err := f.storedBlock(ctx, i, b)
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

// storedBlock returns the block at off of slice i's document: the aligned
// MaxGetFileLimit bytes there, the only request shape Telegram always
// accepts, or fewer at the end of the document. It fails with ErrSliceLost
// when the document is shorter than the slice must store.
func (f *File) storedBlock(ctx context.Context, i int, off int64) ([]byte, error) {
	if l := &f.last; l.data != nil && l.slice == i && l.off == off {
		return l.data, nil
	}
	sl := f.layout.Slices[i]
	size := sl.Size
	if f.key != nil {
		size = encryption.StoredSize(sl.Size)
	}
	want := min(telegram.MaxGetFileLimit, size-off)
	data, err := f.getFile(ctx, sl, off)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) < want {
		return nil, fmt.Errorf("slice %d: Telegram returned %d bytes at offset %d, want %d: %w", i, len(data), off, want, ErrSliceLost)
	}
	f.last.slice, f.last.off, f.last.data = i, off, data[:want]
	return data[:want], nil
}

// getFile reads the block at off of slice sl from its first readable
// location.
func (f *File) getFile(ctx context.Context, sl tree.Slice, off int64) ([]byte, error) {
	var errs []error
	for _, loc := range sl.Locations {
		data, err := f.getFileAt(ctx, loc, off)
		if err == nil {
			return data, nil
		}
		errs = append(errs, err)
		if !errors.Is(err, ErrSliceLost) {
			break
		}
	}
	return nil, errors.Join(errs...)
}

func (f *File) getFileAt(ctx context.Context, loc tree.Location, off int64) ([]byte, error) {
	w, tc, err := f.reader(loc.ChannelID)
	if err != nil {
		return nil, err
	}
	for refreshes := 0; ; refreshes++ {
		doc, err := f.document(ctx, w, tc, loc)
		if err != nil {
			return nil, err
		}
		data, err := w.Client().GetFile(ctx, doc, off, telegram.MaxGetFileLimit)
		if errors.Is(err, telegram.ErrFileReferenceExpired) && refreshes < maxRefreshes {
			delete(f.docs, loc)
			continue
		}
		if err != nil {
			f.s.floodWaited(w, err)
			return nil, fmt.Errorf("Worker %s: read message %d of channel %q: %w", w.Name, loc.MessageID, f.channels[loc.ChannelID].Title, err)
		}
		return data, nil
	}
}

// reader returns the Worker that reads channel id, and the channel as it
// sees it. The scheduler picks it on first use, and again once it is
// flood-waited: a flood-waited Worker gets no reads (the documents it
// fetched are then forgotten, as they are its own).
//
// TODO(07): switch Workers when a read hits a flood wait, multi-Worker
// reads.
func (f *File) reader(id int64) (*worker.Worker, telegram.Channel, error) {
	c, ok := f.channels[id]
	if !ok {
		return nil, telegram.Channel{}, fmt.Errorf("storage channel %d is unknown", id)
	}
	if w := f.readers[id]; w != nil && time.Now().Before(f.s.o.Schedule.FloodedUntil(w)) {
		delete(f.readers, id)
		maps.DeleteFunc(f.docs, func(loc tree.Location, _ telegram.Document) bool { return loc.ChannelID == id })
	}
	w := f.readers[id]
	if w == nil {
		var err error
		if w, _, err = f.s.o.Schedule.Read(c); err != nil {
			return nil, telegram.Channel{}, err
		}
		f.readers[id] = w
	}
	tc, _ := c.For(w.ID)
	return w, tc, nil
}

// floodWaited tells the scheduler when err is a flood wait of w's.
func (s *Store) floodWaited(w *worker.Worker, err error) {
	if f, ok := telegram.AsFloodWait(err); ok {
		s.o.Schedule.FloodWait(w, f.Duration)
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

// document returns the document of the message at loc as w sees it,
// fetching the message unless it is cached.
func (f *File) document(ctx context.Context, w *worker.Worker, tc telegram.Channel, loc tree.Location) (telegram.Document, error) {
	if d, ok := f.docs[loc]; ok {
		return d, nil
	}
	msgs, err := w.Client().GetMessages(ctx, tc, []int{loc.MessageID})
	if err != nil {
		f.s.floodWaited(w, err)
		return telegram.Document{}, fmt.Errorf("Worker %s: fetch message %d of channel %q: %w", w.Name, loc.MessageID, f.channels[loc.ChannelID].Title, err)
	}
	if len(msgs) != 1 || msgs[0].Document == nil {
		f.s.markLost(ctx, loc, f.channels[loc.ChannelID].Title)
		return telegram.Document{}, fmt.Errorf("message %d of channel %q: %w", loc.MessageID, f.channels[loc.ChannelID].Title, ErrSliceLost)
	}
	f.docs[loc] = *msgs[0].Document
	return *msgs[0].Document, nil
}
