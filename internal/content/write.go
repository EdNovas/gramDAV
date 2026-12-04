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
	"gramdav/internal/telegram"
	"gramdav/internal/tree"
	"gramdav/internal/worker"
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
	workers := s.o.Workers()
	if len(workers) == 0 {
		return false, ErrNoWorker
	}
	ch, err := channel.Place(ctx, s.o.Pool, s.o.MaxMessages, s.usable(workers))
	if err != nil {
		return false, err
	}
	var (
		format    = tree.FormatPlain
		key       *encryption.FileKey // nil: unencrypted
		sealedKey []byte
	)
	if s.o.Encrypt {
		format = tree.FormatEncrypted
		key, sealedKey = encryption.NewFileKey(s.o.Key)
	}

	// The upload runs on its own goroutine with a context that outlives
	// the request, fed through a pipe from this one, which alone reads the
	// body. When this goroutine gives up, it calls abandon; the upload then
	// deletes what it posted instead of handing it over.
	type result struct {
		layout tree.Layout
		err    error
	}
	pr, pw := io.Pipe()
	results := make(chan result)
	abandoned := make(chan struct{})
	var why string // written before abandoned is closed
	abandon := func(reason string) {
		why = reason
		close(abandoned)
	}
	s.wg.Go(func() {
		l, err := s.upload(s.bg, ch, key, pr, o.Size)
		pr.CloseWithError(err)
		select {
		case results <- result{l, err}:
		case <-abandoned:
			if err == nil {
				s.deleteMessages(ch, l, why)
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
		s.wg.Go(func() { s.deleteMessages(ch, l, "it does not match the request body") })
		return false, fmt.Errorf("uploaded %d bytes of a %d-byte body", l.Size, n)
	}
	l.Format, l.FileKey, l.SHA1 = format, sealedKey, sum
	// Commit even if the client has just gone: the content is complete.
	created, err = s.o.Tree.PutFile(context.WithoutCancel(ctx), p, mtime, l)
	if err != nil {
		s.wg.Go(func() { s.deleteMessages(ch, l, "storing the file failed: "+err.Error()) })
		return false, err
	}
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
// stream, with a Worker chosen per slice and that Worker's slice size. key
// encrypts them unless it is nil; a slice then holds as many whole
// encryption segments as fit in the slice size. size is r's length if
// known, else -1. On failure it deletes the slices it posted. The returned
// layout has no Format, FileKey or SHA1 yet.
//
// TODO(05): slices come from the spool instead of a request body.
// TODO(06): the scheduler picks the Worker and handles flood waits.
func (s *Store) upload(ctx context.Context, ch channel.Channel, key *encryption.FileKey, r io.Reader, size int64) (l tree.Layout, err error) {
	defer func() {
		if err != nil {
			s.deleteMessages(ch, l, "its upload failed")
		}
	}()
	br := bufio.NewReader(r)
	for {
		if _, err := br.Peek(1); errors.Is(err, io.EOF) {
			return l, nil
		} else if err != nil {
			return l, err
		}
		w, err := s.pickWorker(ch)
		if err != nil {
			return l, err
		}
		capacity := sliceCapacity(w.Limits().SliceSize, key)
		if capacity <= 0 {
			return l, fmt.Errorf("Worker %s: slice size %d is smaller than one encrypted segment (%d bytes)",
				w.Name, w.Limits().SliceSize, encryption.StoredSegmentSize)
		}
		known := int64(-1)
		if size >= 0 {
			known = min(size-l.Size, capacity)
		}
		sl, err := s.uploadSlice(ctx, w, ch, key, l.Size, io.LimitReader(br, capacity), known)
		if sl.Locations != nil {
			l.Slices = append(l.Slices, sl)
			l.Size += sl.Size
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
// ch, with w, as one document message, encrypted with key unless it is nil.
// With a key, offset must be on a segment boundary, and r must hold whole
// segments unless it ends the file. size is r's length if known, else -1.
// If Telegram posted a message, the returned slice has its location, even
// with an error.
func (s *Store) uploadSlice(ctx context.Context, w *worker.Worker, ch channel.Channel, key *encryption.FileKey, offset int64, r io.Reader, size int64) (tree.Slice, error) {
	tc, _ := ch.For(w.ID)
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
	msg, err := telegram.Upload(ctx, w.Client(), tc, cr, telegram.UploadOptions{
		Size:     stored,
		MaxParts: int(w.Limits().UploadLimit / telegram.PartSize),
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

// deleteMessages deletes the messages of slices that did not become part of
// a file, so that the channel holds no message the database does not know.
// It runs in the background context; a message it cannot delete is logged
// as an orphan.
//
// TODO(05): record uploads in the database, so that orphans can be found
// after a crash or a failed delete.
func (s *Store) deleteMessages(ch channel.Channel, l tree.Layout, why string) {
	var ids []int
	for _, loc := range l.Messages() {
		ids = append(ids, loc.MessageID)
	}
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(s.bg, time.Minute)
	defer cancel()
	err := func() error {
		w, err := s.pickWorker(ch)
		if err != nil {
			return err
		}
		tc, _ := ch.For(w.ID)
		for len(ids) > 0 {
			batch := ids[:min(len(ids), telegram.MaxMessagesPerCall)]
			if err := w.Client().DeleteMessages(ctx, tc, batch); err != nil {
				return err
			}
			ids = ids[len(batch):]
		}
		return nil
	}()
	if err != nil {
		s.o.Log.Error("could not delete the slices of content that was not stored; they are orphans in their channel",
			"why", why, "channel", ch.Title, "telegram_id", ch.TelegramID, "message_ids", ids, "err", err)
		return
	}
	s.o.Log.Info("deleted the slices of content that was not stored", "why", why, "channel", ch.Title, "slices", len(l.Slices))
}
