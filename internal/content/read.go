package content

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	"gramdav/internal/channel"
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
}

// Open opens the file n for reading. A damaged file (one with a lost slice)
// cannot be opened: Open fails with ErrSliceLost.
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
	if f.channels, err = channel.ByID(ctx, s.o.Pool); err != nil {
		return nil, err
	}
	return f, nil
}

// Size is the file's size in bytes.
func (f *File) Size() int64 { return f.layout.Size }

// Reader returns a reader of length bytes of the file starting at off. It
// fetches the bytes block by block as they are read. It fails with
// ErrSliceLost when a slice is gone, and with Telegram's error (such as a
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
// block of the slice holding pos reaches. A block is the aligned
// MaxGetFileLimit bytes of the slice's document that pos falls in, the only
// request shape Telegram always accepts; what is not needed is cropped.
//
// TODO(04): for encrypted formats, map file offsets to stored offsets and
// decrypt the segments the block holds.
func (f *File) block(ctx context.Context, pos, end int64) ([]byte, error) {
	slices := f.layout.Slices
	i := sort.Search(len(slices), func(i int) bool { return slices[i].Offset+slices[i].Size > pos })
	if i == len(slices) {
		return nil, io.EOF
	}
	sl := slices[i]
	inSlice := pos - sl.Offset
	blockOff := inSlice / telegram.MaxGetFileLimit * telegram.MaxGetFileLimit
	want := min(telegram.MaxGetFileLimit, sl.Size-blockOff)
	data, err := f.getFile(ctx, sl, blockOff)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) < want {
		return nil, fmt.Errorf("slice %d: Telegram returned %d bytes at offset %d, want %d: %w", i, len(data), blockOff, want, ErrSliceLost)
	}
	data = data[:want]
	return data[inSlice-blockOff : min(want, end-sl.Offset-blockOff)], nil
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
			return nil, fmt.Errorf("Worker %s: read message %d of channel %q: %w", w.Name, loc.MessageID, f.channels[loc.ChannelID].Title, err)
		}
		return data, nil
	}
}

// reader returns the Worker that reads channel id, and the channel as it
// sees it.
func (f *File) reader(id int64) (*worker.Worker, telegram.Channel, error) {
	c, ok := f.channels[id]
	if !ok {
		return nil, telegram.Channel{}, fmt.Errorf("storage channel %d is unknown", id)
	}
	w := f.readers[id]
	if w == nil {
		var err error
		if w, err = f.s.pickWorker(c); err != nil {
			return nil, telegram.Channel{}, err
		}
		f.readers[id] = w
	}
	tc, _ := c.For(w.ID)
	return w, tc, nil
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
		return telegram.Document{}, fmt.Errorf("Worker %s: fetch message %d of channel %q: %w", w.Name, loc.MessageID, f.channels[loc.ChannelID].Title, err)
	}
	if len(msgs) != 1 || msgs[0].Document == nil {
		f.s.markLost(ctx, loc, f.channels[loc.ChannelID].Title)
		return telegram.Document{}, fmt.Errorf("message %d of channel %q: %w", loc.MessageID, f.channels[loc.ChannelID].Title, ErrSliceLost)
	}
	f.docs[loc] = *msgs[0].Document
	return *msgs[0].Document, nil
}
