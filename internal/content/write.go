package content

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"time"

	"gramdav/internal/channel"
	"gramdav/internal/encryption"
	"gramdav/internal/schedule"
	"gramdav/internal/telegram"
	"gramdav/internal/tree"
)

// PutOptions describe a plain PUT's body.
type PutOptions struct {
	// Size is the body's length if the client said it, else -1.
	Size int64
	// MaxSize is the largest body accepted (config webdav.max_put_size).
	MaxSize int64
	// SHA1 is the checksum the client sent (OC-Checksum), or nil.
	SHA1 []byte
}

// Errors returned by Put.
var (
	// ErrTooLarge means the body is longer than PutOptions.MaxSize.
	ErrTooLarge = errors.New("the file is larger than a plain PUT may store; upload it in chunks")
	// ErrChecksumMismatch means the body's SHA-1 is not the one the client
	// sent.
	ErrChecksumMismatch = errors.New("the content does not match the checksum the client sent")
	// ErrTimeout means Telegram did not confirm the upload within
	// Options.Wait. The upload goes on in the background and its messages
	// are deleted when it ends.
	ErrTimeout = errors.New("Telegram has not confirmed the upload in time; try again")
)

// BodyError is an error reading the request body.
type BodyError struct{ Err error }

func (e *BodyError) Error() string { return "read request body: " + e.Err.Error() }
func (e *BodyError) Unwrap() error { return e.Err }

// Put stores body as the content of the file p with modification time
// mtime, replacing the content p had, and reports whether p is new. It
// returns once Telegram has confirmed every slice and the file is committed
// to the tree, or with ErrTimeout when that takes longer than Options.Wait
// after the body has arrived. Put reads body only until it returns.
func (s *Store) Put(ctx context.Context, p tree.Path, mtime time.Time, body io.Reader, o PutOptions) (created bool, err error) {
	if o.Size > o.MaxSize {
		return false, ErrTooLarge
	}
	if err := s.o.Tree.CheckPut(ctx, p); err != nil {
		return false, err
	}
	ch, nc, err := s.place(ctx)
	if err != nil {
		return false, err
	}
	// The PUT is recorded, with every slice it posts, until it commits:
	// what it posted is deleted if it does not, also after a restart.
	id, err := s.insertPut(ctx)
	if err != nil {
		return false, err
	}
	abort := func(l tree.Layout, why string) {
		s.abort(id, why, l.Slices)
		s.setLive(id, false)
	}

	// The upload runs on its own goroutine with a context that outlives
	// the request, fed through a pipe from this one, which alone reads the
	// body. When this goroutine gives up, it calls abandon; the upload then
	// deletes what it posted instead of handing it over. It also does when
	// it fails.
	type result struct {
		layout tree.Layout
		err    error
	}
	pr, pw := io.Pipe()
	results := make(chan result)
	abandoned := make(chan struct{})
	// waits ends the upload's waits (for a Worker, out flood waits) once
	// it is abandoned; nothing it sends is interrupted.
	waits, stopWaiting := context.WithCancel(s.bg)
	var why string // written before abandoned is closed
	abandon := func(reason string) {
		why = reason
		close(abandoned)
		stopWaiting()
	}
	s.wg.Go(func() {
		defer stopWaiting()
		l, err := s.upload(waits, id, ch, nc.key, pr, o.Size)
		pr.CloseWithError(err)
		if err != nil {
			abort(l, "its upload failed: "+err.Error())
		}
		select {
		case results <- result{l, err}:
		case <-abandoned:
			if err == nil {
				abort(l, why)
			}
		}
	})

	h := sha1.New()
	n, err := io.Copy(pw, io.TeeReader(&limitedBody{r: body, left: o.MaxSize}, h))
	if err != nil {
		var be *BodyError
		if errors.Is(err, ErrTooLarge) || errors.As(err, &be) {
			pw.CloseWithError(err)
			abandon(err.Error())
			return false, err
		}
		// The upload failed and closed the pipe; it has the reason.
		return false, (<-results).err
	}
	pw.Close()
	sum := h.Sum(nil)
	if o.SHA1 != nil && !bytes.Equal(o.SHA1, sum) {
		abandon(ErrChecksumMismatch.Error())
		return false, ErrChecksumMismatch
	}

	timer := time.NewTimer(s.o.Wait)
	defer timer.Stop()
	var res result
	select {
	case res = <-results:
	case <-timer.C:
		abandon("Telegram confirmed it after the client was told to retry")
		return false, ErrTimeout
	case <-ctx.Done():
		abandon("the client went away")
		return false, ctx.Err()
	}
	if res.err != nil {
		return false, res.err
	}
	l := res.layout
	if l.Size != n {
		s.wg.Go(func() { abort(l, "it does not match the request body") })
		return false, fmt.Errorf("uploaded %d bytes of a %d-byte body", l.Size, n)
	}
	l = nc.layout(l, sum)
	// Commit even if the client has just gone: the content is complete.
	created, err = s.o.Tree.PutFileThen(context.WithoutCancel(ctx), p, mtime, l, putCommitted(id))
	if err != nil {
		s.wg.Go(func() { abort(l, "storing the file failed: "+err.Error()) })
		return false, err
	}
	s.setLive(id, false)
	return created, nil
}

// limitedBody reads a request body, failing with ErrTooLarge once it is
// longer than left bytes, and with *BodyError when reading fails.
type limitedBody struct {
	r    io.Reader
	left int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, ErrTooLarge
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return 0, ErrTooLarge
	}
	if err != nil && !errors.Is(err, io.EOF) {
		err = &BodyError{err}
	}
	return n, err
}

// upload cuts the file's bytes r into slices and uploads each to ch, as a
// stream, with a Worker the scheduler picks per slice and that Worker's
// slice size. key encrypts them unless it is nil; a slice then holds as
// many whole encryption segments as fit in the slice size. size is r's
// length if known, else -1. It records every slice posted as one of the
// upload id's. The returned layout, which has no Format, FileKey or SHA1
// yet, holds the slices posted also on failure.
//
// ctx bounds the waits: for a free Worker (at most Options.Wait each) and
// out flood waits in place. The slices are sent with the Store's
// background context, which a client cannot interrupt halfway. A slice's
// bytes are gone once sent: when its Worker must wait longer than in place
// (schedule.ErrFlooded) or is lost, the upload fails, and the client sends
// the file again (chunked uploads send slices again from the spool instead:
// upload.send).
func (s *Store) upload(ctx context.Context, id int64, ch channel.Channel, key *encryption.FileKey, r io.Reader, size int64) (l tree.Layout, err error) {
	br := bufio.NewReader(r)
	for {
		if _, err := br.Peek(1); errors.Is(err, io.EOF) {
			return l, nil
		} else if err != nil {
			return l, err
		}
		slot, err := s.o.Schedule.Upload(ctx, ch, schedule.UploadOptions{MaxWait: s.o.Wait})
		if err != nil {
			return l, err
		}
		w := slot.Worker
		capacity := sliceCapacity(w.Limits().SliceSize, key)
		if capacity <= 0 {
			slot.Release()
			return l, capacityError(w)
		}
		known := int64(-1)
		if size >= 0 {
			known = min(size-l.Size, capacity)
		}
		sl, err := s.uploadSlice(slot, ch, key, l.Size, io.LimitReader(br, capacity), known)
		slot.Release()
		if sl.Locations != nil {
			l.Slices = append(l.Slices, sl)
			l.Size += sl.Size
			if rerr := s.recordSlice(id, sl); rerr != nil && err == nil {
				err = rerr
			}
		}
		if err != nil {
			return l, fmt.Errorf("Worker %s: upload slice %d: %w", w.Name, len(l.Slices), err)
		}
	}
}

// sliceCapacity is how many bytes of a file a slice of at most sliceSize
// stored bytes holds: all of them unencrypted, whole segments encrypted.
func sliceCapacity(sliceSize int64, key *encryption.FileKey) int64 {
	if key == nil {
		return sliceSize
	}
	return encryption.SliceCapacity(sliceSize)
}

// uploadSlice uploads r, the file's bytes from offset on, as one slice to
// ch, with the slot's Worker, as one document message, encrypted with key
// unless it is nil. With a key, offset must be on a segment boundary, and r
// must hold whole segments unless it ends the file. size is r's length if
// known, else -1. If Telegram posted a message, the returned slice has its
// location, even with an error.
//
// It sends with the Store's background context: only the end of the Store
// interrupts a slice halfway.
func (s *Store) uploadSlice(slot *schedule.Slot, ch channel.Channel, key *encryption.FileKey, offset int64, r io.Reader, size int64) (tree.Slice, error) {
	w := slot.Worker
	plain := &countingReader{r: r}
	var body io.Reader = plain
	stored := size
	if key != nil {
		if offset%encryption.SegmentSize != 0 {
			return tree.Slice{}, fmt.Errorf("encrypted slice at offset %d, not on a segment boundary", offset)
		}
		body = key.Encrypt(plain, offset/encryption.SegmentSize)
		if size >= 0 {
			stored = encryption.StoredSize(size)
		}
	}
	cr := &countingReader{r: body}
	msg, err := telegram.Upload(s.bg, slot.Client(), slot.Channel, cr, telegram.UploadOptions{
		Size:        stored,
		MaxParts:    int(w.Limits().UploadLimit / telegram.PartSize),
		OnFloodWait: slot.OnFloodWait,
	})
	if err != nil {
		return tree.Slice{}, err
	}
	sl := tree.Slice{Offset: offset, Size: plain.n, Locations: []tree.Location{{ChannelID: ch.ID, MessageID: msg.ID}}}
	if msg.Document == nil || msg.Document.Size != cr.n {
		return sl, fmt.Errorf("Telegram stored a document of another size than the %d bytes sent", cr.n)
	}
	return sl, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// deleteMessageIDs deletes the messages ids from ch with a member Worker
// that is not flood-waited. A flood wait it runs into is reported to the
// scheduler and returned: the caller tries again later.
func (s *Store) deleteMessageIDs(ctx context.Context, ch channel.Channel, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	w, tc, err := s.o.Schedule.Member(ctx, ch, nil)
	if err != nil {
		return err
	}
	for len(ids) > 0 {
		batch := ids[:min(len(ids), telegram.MaxMessagesPerCall)]
		if err := w.Client().DeleteMessages(ctx, tc, batch); err != nil {
			if f, ok := telegram.AsFloodWait(err); ok {
				s.o.Schedule.FloodWait(w, f.Duration)
			}
			return fmt.Errorf("Worker %s: delete messages: %w", w.Name, err)
		}
		ids = ids[len(batch):]
	}
	return nil
}
