package content

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	"gramdav/internal/channel"
	"gramdav/internal/schedule"
	"gramdav/internal/telegram"
	"gramdav/internal/tree"
	"gramdav/internal/worker"
)

// Chunked uploads (Nextcloud protocol, ADR-0004). A client starts an upload
// (BeginUpload), sends the file in chunks in file order (WriteChunk), and
// commits it to a path (FinishUpload); or cancels it (CancelUpload).
//
// Chunks are written to the spool (spool.go) and acknowledged once they are
// there. The spool cuts the file into slices of the Worker's slice size;
// each upload has a goroutine (upload.run) that uploads every slice as soon
// as it is complete and deletes its spool file once Telegram has confirmed
// it. An upload spools at most two slices: the one being uploaded and the
// one being received; a chunk that would need a third waits, at most
// Options.Wait at a time, then fails with ErrSpoolFull (503), which rclone
// retries. The spool is authoritative: chunk bytes the upload already has
// are skipped, never compared or replaced (ADR-0006).
//
// The first MOVE ends the upload's input; the last, short slice is uploaded
// then. A MOVE waits up to Options.Wait for Telegram to confirm every slice,
// else fails with ErrNotConfirmed (423), which rclone retries with backoff.
// Once every slice is confirmed, a MOVE commits the file in one transaction
// that also turns the upload's record into a committed one, which makes a
// repeated MOVE succeed for Options.RepeatedMoveWindow.
//
// An upload that does not become a file (cancelled, failed, idle for
// Options.IdleTimeout, or cut short by a restart) has its spool removed and
// the messages it posted deleted. Every message is recorded in the database
// (upload_slices) as soon as Telegram has posted it, so that this works
// across restarts too; New marks every upload of an earlier run aborted and
// the sweeper (records.go) deletes their messages.
//
// A plain PUT (Store.Put, write.go) is an upload too, with its request body
// as its only chunk and the end of the body as its MOVE.

// Errors of chunked uploads.
var (
	// ErrNoUpload means there is no upload by that name: never started,
	// cancelled, or ended by a restart. A MOVE must answer 409 for it,
	// never 404: rclone takes a 404 after a 423 for success and then
	// deletes the old file it overwrote.
	ErrNoUpload = errors.New("no such upload in progress; upload the file again")
	// ErrUploadExists means an upload by that name is in progress.
	ErrUploadExists = errors.New("an upload by that name is in progress")
	// ErrUploadFailed means the upload cannot become a file any more.
	ErrUploadFailed = errors.New("the upload failed; upload the file again")
	// ErrChunkGap means a chunk starts after the bytes received so far.
	ErrChunkGap = errors.New("the chunk does not continue the bytes received so far")
	// ErrUploadFinishing means a chunk came after the upload was moved.
	ErrUploadFinishing = errors.New("the upload is being committed and takes no more chunks")
	// ErrSpoolFull means the chunk did not fit in the spool in time: the
	// slices before it are still being uploaded, or the disk is full.
	ErrSpoolFull = errors.New("the spool is full until Telegram confirms a slice; try again")
	// ErrNotConfirmed means Telegram has not confirmed every slice of the
	// upload yet.
	ErrNotConfirmed = errors.New("Telegram has not confirmed every slice of the upload yet; try again")
	// ErrDailyCap means every Worker has uploaded its daily cap today; new
	// chunked uploads start again tomorrow. Files rclone sends as plain
	// PUTs are still taken.
	ErrDailyCap = errors.New("every Worker has reached its daily upload cap; try again tomorrow")

	errCancelled = errors.New("the upload was cancelled")
	errIdle      = errors.New("the upload was idle for too long")
)

// uploadKey names an upload: /dav/uploads/<credential>/<name>/.
type uploadKey struct{ credential, name string }

// upload is an upload in progress: a chunked upload, or a plain PUT. See
// the comment at the top.
type upload struct {
	s   *Store
	id  int64
	key uploadKey // zero for a plain PUT
	// plain marks a plain PUT (Store.Put): its body is its only chunk, and
	// once committed, nothing is kept of it for repeated MOVEs.
	plain bool
	ch    channel.Channel
	// waits ends when the upload does: it bounds the uploader's waits for
	// a Worker and out flood waits, never a slice being sent.
	waits       context.Context
	stopWaiting context.CancelFunc
	content     newContent
	capacity    int64 // file bytes per spooled slice
	dir         string

	// writing holds a token while a request appends to the upload or
	// finishes it, so that one does at a time.
	writing chan struct{}
	// tail holds the bytes received of the encryption segment that is not
	// complete yet, of encrypted content; sealed is where segments are
	// encrypted (spool.go). Only the holder of the writing token uses them.
	tail, sealed []byte

	mu sync.Mutex
	// changed is closed and replaced whenever a field below changes.
	changed  chan struct{}
	received int64     // file bytes received: the offset of the next one
	sum      hash.Hash // SHA-1 of the bytes received
	// recv is the slice being received and sending the one the uploader
	// has; either may be nil.
	recv, sending *spooled
	// slices are the slices Telegram has posted, in file order.
	slices    []tree.Slice
	finishing bool // a MOVE came: the upload takes no more chunks
	committed bool
	dst       tree.Path // where it was committed
	// err is why the upload ended without becoming a file.
	err     error
	lastUse time.Time
}

// BeginUpload starts the upload name of credential (MKCOL
// /dav/uploads/<credential>/<name>/). An upload by that name that failed is
// replaced; a committed one is forgotten.
//
// Once every Worker has reached its daily cap, it refuses new uploads with
// ErrDailyCap; an upload begun before goes on.
func (s *Store) BeginUpload(ctx context.Context, credential, name string) error {
	key := uploadKey{credential, name}
	s.uploadsMu.Lock()
	defer s.uploadsMu.Unlock()
	if u := s.uploads[key]; u != nil {
		u.mu.Lock()
		failed := u.failure() != nil
		u.mu.Unlock()
		if !failed {
			return ErrUploadExists
		}
		delete(s.uploads, key)
	}
	if s.o.Schedule.CapReached() {
		s.o.Log.Warn("refused a chunked upload: every Worker has reached its daily cap (worker.daily_cap)",
			"upload", name, "credential", credential)
		return ErrDailyCap
	}
	u, err := s.newUpload(ctx, key, false)
	if err != nil {
		return err
	}
	s.uploads[key] = u
	s.runLocked(u)
	return nil
}

// newUpload records a new upload, chunked (key) or a plain PUT (plain), and
// creates its spool directory. It places the file in a storage channel. The
// spool cuts it into slices of the largest slice size among the channel's
// Workers; each slice goes to whichever Worker the scheduler picks, and one
// with smaller slices cuts it smaller (send). Start its uploader with
// runLocked.
func (s *Store) newUpload(ctx context.Context, key uploadKey, plain bool) (*upload, error) {
	ch, nc, err := s.place(ctx)
	if err != nil {
		return nil, err
	}
	var capacity int64
	for _, w := range s.o.Schedule.Workers() {
		if _, ok := ch.For(w.ID); ok {
			capacity = max(capacity, sliceCapacity(w.Limits().SliceSize, nc.key))
		}
	}
	if capacity <= 0 {
		return nil, ErrNoWorker
	}
	var id int64
	if plain {
		id, err = s.insertPut(ctx)
	} else {
		id, err = s.insertUpload(ctx, key)
	}
	if err != nil {
		return nil, err
	}
	dir := spoolDirOf(s.o.SpoolDir, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		s.dropRecord(id)
		return nil, fmt.Errorf("create the upload's spool directory: %w", err)
	}
	waits, stopWaiting := context.WithCancel(s.bg)
	return &upload{
		s: s, id: id, key: key, plain: plain, ch: ch, waits: waits, stopWaiting: stopWaiting, content: nc, capacity: capacity, dir: dir,
		writing: make(chan struct{}, 1), changed: make(chan struct{}), sum: sha1.New(), lastUse: s.o.Now(),
	}, nil
}

// runLocked starts u's uploader. Call it with s.uploadsMu held.
func (s *Store) runLocked(u *upload) {
	s.live[u.id] = true
	s.wg.Go(u.run)
}

// WriteChunk appends the chunk holding the file's bytes [first, last] to the
// upload name of credential, reading them from body. Bytes the upload has
// already received are skipped: what the spool holds stands. It returns once
// the chunk is in the spool.
func (s *Store) WriteChunk(ctx context.Context, credential, name string, first, last int64, body io.Reader) error {
	if first < 0 || last < first {
		return fmt.Errorf("%w: bytes %d-%d", ErrChunkGap, first, last)
	}
	u := s.lookup(uploadKey{credential, name})
	if u == nil {
		return ErrNoUpload
	}
	if err := u.acquire(ctx); err != nil {
		return ErrSpoolFull
	}
	defer u.release()
	u.mu.Lock()
	u.lastUse = s.o.Now()
	err := u.failure()
	if err == nil && u.finishing {
		err = ErrUploadFinishing
	}
	received := u.received
	u.mu.Unlock()
	if err != nil {
		return err
	}
	if first > received {
		return fmt.Errorf("%w: it starts at byte %d, but %d bytes were received so far", ErrChunkGap, first, received)
	}
	n := last - first + 1
	body = io.LimitReader(body, n)
	if skip := received - first; skip > 0 {
		if _, err := io.CopyN(io.Discard, body, min(skip, n)); err != nil {
			return &BodyError{err}
		}
		if skip >= n {
			return nil
		}
		n -= skip
	}
	buf := make([]byte, min(n, 256<<10))
	for n > 0 {
		k, err := io.ReadFull(body, buf[:min(n, int64(len(buf)))])
		if k > 0 {
			if err := u.append(ctx, buf[:k]); err != nil {
				return err
			}
			n -= int64(k)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return &BodyError{errors.New("the chunk is shorter than its name says")}
		}
		if err != nil {
			return &BodyError{err}
		}
	}
	return nil
}

// FinishUpload commits the upload name of credential as the file dst with
// modification time mtime (MOVE .../.file), and reports whether dst is new.
// sum is the SHA-1 the client sent, or nil. It waits up to Options.Wait for
// Telegram to confirm every slice, then fails with ErrNotConfirmed. A
// repeated MOVE of a committed upload succeeds for
// Options.RepeatedMoveWindow.
func (s *Store) FinishUpload(ctx context.Context, credential, name string, dst tree.Path, mtime time.Time, sum []byte) (created bool, err error) {
	key := uploadKey{credential, name}
	u := s.lookup(key)
	if u == nil {
		return false, s.committedBefore(ctx, key, dst)
	}
	if err := u.finish(ctx, dst, sum); err != nil {
		if errors.Is(err, ErrChecksumMismatch) {
			s.forget(u)
		}
		return false, err
	}
	return u.commit(ctx, dst, mtime)
}

// CancelUpload cancels the upload name of credential (DELETE
// /dav/uploads/<credential>/<name>/): its spool is removed and the slices it
// posted are deleted, in the background. Cancelling a committed upload only
// forgets it; its slices are the file's.
func (s *Store) CancelUpload(ctx context.Context, credential, name string) error {
	key := uploadKey{credential, name}
	s.uploadsMu.Lock()
	u := s.uploads[key]
	delete(s.uploads, key)
	s.uploadsMu.Unlock()
	if u != nil && u.end(errCancelled) {
		return nil
	}
	forgot, err := s.forgetCommitted(ctx, key)
	if err != nil {
		return err
	}
	if u == nil && !forgot {
		return ErrNoUpload
	}
	return nil
}

func (s *Store) lookup(key uploadKey) *upload {
	s.uploadsMu.Lock()
	defer s.uploadsMu.Unlock()
	return s.uploads[key]
}

// forget removes u from the uploads by name.
func (s *Store) forget(u *upload) {
	s.uploadsMu.Lock()
	defer s.uploadsMu.Unlock()
	if s.uploads[u.key] == u {
		delete(s.uploads, u.key)
	}
}

// acquire waits up to Options.Wait for the upload's writing token.
func (u *upload) acquire(ctx context.Context) error {
	select {
	case u.writing <- struct{}{}:
		return nil
	default:
	}
	timer := time.NewTimer(u.s.o.Wait)
	defer timer.Stop()
	select {
	case u.writing <- struct{}{}:
		return nil
	case <-timer.C:
		return errors.New("another request is busy with the upload")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (u *upload) release() { <-u.writing }

// broadcast wakes everyone waiting for a change. Call it with u.mu held.
func (u *upload) broadcast() {
	close(u.changed)
	u.changed = make(chan struct{})
}

// wait waits for a change, up to timer, ctx or the Store's end. Call it with
// u.mu held; it holds it again when it returns. timeout is the error when
// timer fires.
func (u *upload) wait(ctx context.Context, timer *time.Timer, timeout error) error {
	changed := u.changed
	u.mu.Unlock()
	defer u.mu.Lock()
	select {
	case <-changed:
		return nil
	case <-timer.C:
		return timeout
	case <-ctx.Done():
		return ctx.Err()
	case <-u.s.bg.Done():
		return ErrShuttingDown
	}
}

// failure returns why the upload can no longer become a file, or nil. Call
// it with u.mu held.
func (u *upload) failure() error {
	if u.err == nil || errors.Is(u.err, ErrUploadFailed) || errors.Is(u.err, ErrChecksumMismatch) {
		return u.err
	}
	return fmt.Errorf("%w: %w", ErrUploadFailed, u.err)
}

// end ends the upload with why unless it is committed, and reports whether
// it is not.
func (u *upload) end(why error) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.committed {
		return false
	}
	u.fail(why)
	return true
}

// fail ends the upload with why, unless it has ended already. Call it with
// u.mu held.
func (u *upload) fail(why error) {
	if u.err == nil {
		u.err = why
		u.stopWaiting()
		u.broadcast()
	}
}

// handOver gives the uploader the slice being received once it is full, or
// once the upload is finishing, if the uploader is free. Call it with u.mu
// held.
func (u *upload) handOver() {
	if u.sending != nil || u.recv == nil || (u.recv.size < u.capacity && !u.finishing) {
		return
	}
	u.recv.received()
	u.sending, u.recv = u.recv, nil
	u.broadcast()
}

// append adds data, the file's next bytes, to the spool. While both spooled
// slices are full it waits, at most Options.Wait at a time (ErrSpoolFull);
// while the disk is full, too. Call it with the writing token.
func (u *upload) append(ctx context.Context, data []byte) error {
	for len(data) > 0 {
		rv, err := u.room(ctx)
		if err != nil {
			return err
		}
		piece := data[:min(int64(len(data)), u.capacity-rv.size)]
		n, err := u.spool(ctx, rv, piece)
		u.mu.Lock()
		rv.size += int64(n)
		u.received += int64(n)
		u.sum.Write(piece[:n])
		u.handOver()
		u.mu.Unlock()
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// room returns the slice being received once it has room, starting one if
// there is none. While it is full and the uploader still has the slice
// before it, room waits up to Options.Wait, then fails with ErrSpoolFull.
func (u *upload) room(ctx context.Context) (*spooled, error) {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	u.mu.Lock()
	defer u.mu.Unlock()
	for {
		if err := u.failure(); err != nil {
			return nil, err
		}
		if u.recv == nil {
			sp, err := newSpooled(u.dir, u.received)
			if err != nil {
				return nil, err
			}
			u.recv = sp
		}
		if u.recv.size < u.capacity {
			return u.recv, nil
		}
		if timer == nil {
			timer = time.NewTimer(u.s.o.Wait)
		}
		if err := u.wait(ctx, timer, ErrSpoolFull); err != nil {
			return nil, err
		}
	}
}

// finish ends the upload's input: it takes no more chunks, and the uploader
// gets the last slice. It checks the client's SHA-1 sum, if any, against the
// bytes received; a mismatch ends the upload. dst must be a place a file can
// be put.
func (u *upload) finish(ctx context.Context, dst tree.Path, sum []byte) error {
	if err := u.acquire(ctx); err != nil {
		return ErrNotConfirmed
	}
	defer u.release()
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastUse = u.s.o.Now()
	if u.committed {
		return nil
	}
	if err := u.failure(); err != nil {
		return err
	}
	if got := u.sum.Sum(nil); sum != nil && !bytes.Equal(got, sum) {
		u.fail(fmt.Errorf("%w: the client sent SHA-1 %x, the upload has %x", ErrChecksumMismatch, sum, got))
		return u.err
	}
	if u.finishing {
		return nil
	}
	if !u.plain { // Put checked it before receiving the body
		if err := u.s.o.Tree.CheckPut(ctx, dst); err != nil {
			return err
		}
	}
	if len(u.tail) > 0 {
		// The file's last segment is complete now: spool it before the
		// uploader can take its slice. Nothing appends any more.
		rv := u.recv
		u.mu.Unlock()
		err := u.writeTail(ctx, rv)
		u.mu.Lock()
		if err != nil {
			u.fail(err)
		}
		if err := u.failure(); err != nil {
			return err
		}
	}
	u.finishing = true
	u.handOver()
	u.broadcast()
	return nil
}

// commit waits up to Options.Wait for every slice to be confirmed, then
// commits the upload as the file dst.
func (u *upload) commit(ctx context.Context, dst tree.Path, mtime time.Time) (created bool, err error) {
	timer := time.NewTimer(u.s.o.Wait)
	defer timer.Stop()
	u.mu.Lock()
	for !u.committed && u.err == nil && (u.sending != nil || u.recv != nil) {
		if err := u.wait(ctx, timer, ErrNotConfirmed); err != nil {
			u.mu.Unlock()
			return false, err
		}
	}
	if u.committed {
		same := slices.Equal(u.dst, dst)
		u.mu.Unlock()
		if !same {
			return false, ErrNoUpload
		}
		return false, nil
	}
	if err := u.failure(); err != nil {
		u.mu.Unlock()
		return false, err
	}
	l := u.content.layout(tree.Layout{Size: u.received, Slices: u.slices}, u.sum.Sum(nil))
	record := u.s.commitRecord(u.id, dst)
	if u.plain {
		record = putCommitted(u.id)
	}
	// Commit even if the client has just gone: the content is complete.
	created, err = u.s.o.Tree.PutFileThen(context.WithoutCancel(ctx), dst, mtime, l, record)
	if err == nil {
		u.committed, u.dst = true, dst
		u.broadcast()
	}
	u.mu.Unlock()
	if err != nil {
		return false, err
	}
	u.s.forget(u)
	if err := os.RemoveAll(u.dir); err != nil {
		u.s.o.Log.Warn("could not remove a committed upload's spool directory", "dir", u.dir, "err", err)
	}
	return created, nil
}

// run is the upload's uploader: it uploads every slice handed over to it,
// until the upload is committed or ends otherwise, and then discards what
// an upload that did not become a file left.
func (u *upload) run() {
	defer u.stopWaiting()
	for {
		sl, ok := u.next()
		if !ok {
			break
		}
		posted, err := u.send(sl)
		if err == nil {
			if rerr := os.Remove(sl.path); rerr != nil {
				u.s.o.Log.Warn("could not remove a confirmed slice from the spool", "file", sl.path, "err", rerr)
			}
		}
		u.mu.Lock()
		u.slices = append(u.slices, posted...)
		if err != nil && u.err == nil {
			u.fail(fmt.Errorf("%w: %w", ErrUploadFailed, err))
			u.s.o.Log.Warn("chunked upload failed", "upload", u.key.name, "credential", u.key.credential, "err", err)
		}
		if err == nil {
			u.sending = nil
			u.handOver()
		}
		u.broadcast()
		u.mu.Unlock()
	}
	u.mu.Lock()
	committed, why, posted := u.committed, u.err, slices.Clone(u.slices)
	u.mu.Unlock()
	if !committed {
		u.s.discard(u, why, posted)
	}
	u.s.setLive(u.id, false)
}

// next waits for a slice to upload. It returns false once the upload has
// ended: committed, failed, cancelled, or stopped with the Store.
func (u *upload) next() (*spooled, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for u.err == nil && !u.committed && u.sending == nil {
		changed := u.changed
		u.mu.Unlock()
		select {
		case <-changed:
		case <-u.s.bg.Done():
		}
		u.mu.Lock()
		if u.s.bg.Err() != nil && !u.committed {
			u.fail(ErrShuttingDown)
		}
	}
	if u.err != nil || u.committed {
		return nil, false
	}
	return u.sending, true
}

// send uploads the spooled slice sl and records each message in the
// database as soon as Telegram has posted it. It returns the slices posted,
// also on error.
//
// Each piece of sl goes to a Worker the scheduler picks, as one slice of
// that Worker's slice size: a Worker whose slices are smaller than the
// spool's cuts sl into several, each starting on an encryption segment
// boundary (ADR-0006). When a piece's Worker must wait longer than in place
// (schedule.ErrFlooded) or is lost, the piece goes again, from the spool, to
// another Worker. Either way the spool's bytes are sent as they are: they
// are encrypted already.
func (u *upload) send(sl *spooled) ([]tree.Slice, error) {
	f, err := os.Open(sl.path)
	if err != nil {
		return nil, fmt.Errorf("open spool file: %w", err)
	}
	defer f.Close()
	var (
		posted []tree.Slice
		lost   []*worker.Worker
	)
	for pos := int64(0); pos < sl.size; {
		slot, err := u.s.o.Schedule.Upload(u.waits, u.ch, schedule.UploadOptions{Skip: lost})
		if err != nil {
			if u.waits.Err() != nil {
				err = u.ended()
			}
			return posted, err
		}
		w := slot.Worker
		n := min(sl.size-pos, sliceCapacity(w.Limits().SliceSize, u.content.key))
		if n <= 0 {
			slot.Release()
			return posted, capacityError(w)
		}
		stored := u.content.storedSize
		r := &abortable{r: io.NewSectionReader(f, stored(pos), stored(n)), u: u}
		slice, err := u.s.uploadSlice(slot, u.ch, sl.offset+pos, n, r, stored(n))
		slot.Release()
		if slice.Locations != nil {
			posted = append(posted, slice)
			if rerr := u.s.recordSlice(u.id, slice); rerr != nil && err == nil {
				err = rerr
			}
		}
		_, authLost := telegram.AsAuthLost(err)
		switch {
		case err == nil:
			pos += n
		case slice.Locations == nil && (errors.Is(err, schedule.ErrFlooded) || authLost):
			u.s.o.Log.Info("sending a slice again with another Worker", "upload", u.key.name,
				"credential", u.key.credential, "offset", sl.offset+pos, "worker", w.Name, "err", err)
			if authLost {
				lost = append(lost, w)
			}
		default:
			if u.waits.Err() != nil {
				err = u.ended()
			}
			return posted, fmt.Errorf("Worker %s: upload the slice at byte %d: %w", w.Name, sl.offset+pos, err)
		}
	}
	return posted, nil
}

// ended returns why the upload ended.
func (u *upload) ended() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.err == nil {
		return ErrShuttingDown
	}
	return u.err
}

// abortable reads a spooled slice for the uploader and fails once the
// upload has ended or the Store is closing. That stops a slice's upload
// before Telegram posts it; cancelling the upload's context instead could
// interrupt the request that posts it, and leave a message nobody knows
// about.
type abortable struct {
	r io.Reader
	u *upload
}

func (a *abortable) Read(p []byte) (int, error) {
	a.u.mu.Lock()
	err := a.u.err
	a.u.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if a.u.s.bg.Err() != nil {
		return 0, ErrShuttingDown
	}
	return a.r.Read(p)
}
