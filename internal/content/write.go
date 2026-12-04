package content

import (
	"context"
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
	// Options.Wait after the body arrived. The upload ends: what it posted
	// is deleted.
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
//
// A plain PUT is an upload like a chunked one (upload.go) whose only chunk
// is the request body: the body goes through the spool, at most two slices
// of it at a time, and each slice is uploaded as soon as it is complete,
// with the same rules for Worker choice, flood waits and lost Workers. A
// slice whose Worker must wait longer than in place, or is lost, goes again
// from the spool with another Worker; while every Worker waits, the PUT
// gets ErrTimeout (503) after Options.Wait, and rclone sends it again.
func (s *Store) Put(ctx context.Context, p tree.Path, mtime time.Time, body io.Reader, o PutOptions) (created bool, err error) {
	if o.Size > o.MaxSize {
		return false, ErrTooLarge
	}
	if err := s.o.Tree.CheckPut(ctx, p); err != nil {
		return false, err
	}
	u, err := s.newUpload(ctx, uploadKey{}, true)
	if err != nil {
		return false, err
	}
	s.uploadsMu.Lock()
	s.runLocked(u)
	s.uploadsMu.Unlock()
	created, err = u.put(ctx, p, mtime, &limitedBody{r: body, left: o.MaxSize}, o.SHA1)
	if err != nil {
		u.end(err)
	}
	return created, err
}

// put receives body, the whole file, commits it as the file p and reports
// whether p is new. sum is the SHA-1 the client sent, or nil.
func (u *upload) put(ctx context.Context, p tree.Path, mtime time.Time, body io.Reader, sum []byte) (created bool, err error) {
	if err := u.receive(ctx, body); err != nil {
		return false, err
	}
	if err := u.finish(ctx, p, sum); err != nil {
		return false, err
	}
	created, err = u.commit(ctx, p, mtime)
	if errors.Is(err, ErrNotConfirmed) {
		return false, ErrTimeout
	}
	return created, err
}

// receive appends what body holds, up to its end, to the spool.
func (u *upload) receive(ctx context.Context, body io.Reader) error {
	if err := u.acquire(ctx); err != nil {
		return err
	}
	defer u.release()
	buf := make([]byte, 256<<10)
	for {
		k, err := body.Read(buf)
		if k > 0 {
			if err := u.append(ctx, buf[:k]); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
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
				s.o.Schedule.FloodWait(w, f)
			}
			return fmt.Errorf("Worker %s: delete messages: %w", w.Name, err)
		}
		ids = ids[len(batch):]
	}
	return nil
}
