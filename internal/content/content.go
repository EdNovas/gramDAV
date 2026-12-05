// Package content moves file content between WebDAV requests and storage
// channels. Writing cuts a file into slices and uploads each as a document
// message ([Store.Put], and chunked uploads: [Store.BeginUpload]); reading
// fetches byte ranges back ([Store.Open]). Which slices make up a file is
// recorded in the tree (tree.Layout); this package does the Telegram side.
//
// Writing: an upload places the file in a storage channel (channel.Place),
// receives it into the spool on local disk, at most two slices at a time,
// uploads each slice as soon as it is complete, and commits the file to the
// tree (tree.Store.PutFile) once Telegram has confirmed every slice. A plain
// PUT ([Store.Put]) receives the file in one request; a chunked upload
// (ADR-0004, upload.go) in chunks over several. Both upload their slices the
// same way (upload.send): a slice whose Worker must wait too long, or is
// lost, goes again from the spool with another Worker. Writing never leaves
// a message behind that the database does not know about (ADR-0003): when
// an upload fails, the client gives up, or the commit fails, the slices
// already posted are deleted again.
//
// Every upload, plain or chunked, and every message it posts is recorded in
// the database (records.go) until the transaction that commits its file, so
// that what a cancelled, failed or interrupted upload posted is deleted,
// also after a restart.
//
// Reading (read.go): a File reads a range of a file in aligned blocks of
// telegram.MaxGetFileLimit and crops them. A Reader is a read stream: it
// requests Options.ReadAhead blocks at once, in memory only, delivers them
// in order, sends a request again when it is slow (Options.ResendAfter), and
// goes on with another Worker when Telegram tells one to wait. Any Worker can
// read any slice: it fetches the message with its own channel access hash,
// and fetches it again when the file reference has expired.
//
// Encryption: with Options.Encrypt, new content is encrypted with a new file
// key (package encryption, tree.FormatEncrypted): uploading encrypts each
// slice as it goes up, and reading decrypts only the segments a range
// touches. Every content records its format, so reading follows the format
// the content was written in, whatever Options.Encrypt says now.
package content

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/channel"
	"gramdav/internal/encryption"
	"gramdav/internal/masterkey"
	"gramdav/internal/schedule"
	"gramdav/internal/tree"
	"gramdav/internal/worker"
)

// DefaultWait is the default of Options.Wait.
const DefaultWait = 4 * time.Minute

// DefaultSendGrace is the default of Options.SendGrace.
const DefaultSendGrace = 30 * time.Second

// Options are what a Store needs.
type Options struct {
	Tree *tree.Store
	Pool *pgxpool.Pool
	// Schedule picks the Worker of every transfer.
	Schedule *schedule.Scheduler
	// MaxMessages is config channels.max_messages.
	MaxMessages int64
	// Wait is how long a request waits for Telegram before it answers:
	// for a plain PUT to be confirmed (then 503), for room in the spool
	// (503) and for a chunked upload's last slices (423). Default
	// DefaultWait. rclone gives up on a request after 5 minutes without
	// response headers.
	Wait time.Duration
	// SendGrace is how long Close lets slices whose bytes are all read
	// finish being posted, so that their messages are recorded and
	// deleted with their upload. Default DefaultSendGrace.
	SendGrace time.Duration
	// Key is the master key, which seals file keys.
	Key masterkey.Key
	// Encrypt makes new content encrypted (config encryption.enabled).
	Encrypt bool
	// SpoolDir, RepeatedMoveWindow and IdleTimeout are config [upload].
	SpoolDir           string
	RepeatedMoveWindow time.Duration
	IdleTimeout        time.Duration
	// ReadAhead is how many blocks a read stream fetches at once ahead of
	// its client; default DefaultReadAhead (config read.read_ahead).
	ReadAhead int
	// ResendAfter is how long a block request may take before it is sent
	// again; default DefaultResendAfter (config read.resend_after).
	ResendAfter time.Duration
	// MultiWorkerReads spreads each read stream's blocks over every Worker
	// that can serve it (config read.multi_worker).
	MultiWorkerReads bool
	// OnBlockRead, if set, is told about every block a read fetched, or
	// failed to, except those no longer needed: for metrics of read
	// latency and resends. It is called from many goroutines and must not
	// block.
	OnBlockRead func(BlockRead)
	// Now is the clock; default time.Now.
	Now func() time.Time
	// WriteSpool writes b at off of the spool file f; default
	// (*os.File).WriteAt. Tests make the spool's disk full with it.
	WriteSpool func(f *os.File, b []byte, off int64) (int, error)
	Log        *slog.Logger
}

// Store reads and writes file content.
type Store struct {
	o Options

	// bg outlives requests: uploads a client gave up on still finish, so
	// that their messages can be deleted.
	bg   context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup
	// sends is what slices are sent to Telegram with. It outlives bg by up
	// to Options.SendGrace, so that a slice being posted when the Store
	// closes is recorded.
	sends     context.Context
	stopSends context.CancelFunc

	uploadsMu sync.Mutex
	// uploads are the chunked uploads in progress, and failed ones until
	// their client cancels them.
	uploads map[uploadKey]*upload
	// live are the IDs of uploads whose goroutine still runs; the sweeper
	// leaves their records alone.
	live map[int64]bool
}

// Errors returned by Store methods, besides tree errors.
var (
	// ErrNoWorker means no Worker is connected that could do the transfer.
	ErrNoWorker = schedule.ErrNoWorker
	// ErrNoWorkerFree means every Worker that could serve a read stream
	// stayed busy for Options.Wait.
	ErrNoWorkerFree = schedule.ErrNoWorkerFree
	// ErrSliceLost means a slice's message no longer exists or holds no
	// document, or not the one the slice stored.
	ErrSliceLost = errors.New("a slice of the file is lost from its storage channel")
	// ErrShortRead means Telegram returned fewer bytes of a slice than its
	// document holds, again and again, although the document is whole.
	ErrShortRead = errors.New("Telegram returned fewer bytes of a slice than it holds; try again")
	// ErrShuttingDown means gramDAV is stopping; the client should try again.
	ErrShuttingDown = errors.New("gramDAV is shutting down; try again")
)

// New returns a Store. Uploads that an earlier run left unfinished are
// cancelled: New empties the spool and marks their records aborted, and the
// Store deletes their messages in the background. Close the Store when done.
func New(ctx context.Context, o Options) (*Store, error) {
	if o.Wait <= 0 {
		o.Wait = DefaultWait
	}
	if o.SendGrace <= 0 {
		o.SendGrace = DefaultSendGrace
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.WriteSpool == nil {
		o.WriteSpool = (*os.File).WriteAt
	}
	if o.ReadAhead <= 0 {
		o.ReadAhead = DefaultReadAhead
	}
	if o.ResendAfter <= 0 {
		o.ResendAfter = DefaultResendAfter
	}
	if err := prepareSpool(o.SpoolDir); err != nil {
		return nil, err
	}
	if err := abortActiveUploads(ctx, o.Pool); err != nil {
		return nil, err
	}
	bg, stop := context.WithCancel(context.Background())
	sends, stopSends := context.WithCancel(context.Background())
	s := &Store{o: o, bg: bg, stop: stop, sends: sends, stopSends: stopSends,
		uploads: map[uploadKey]*upload{}, live: map[int64]bool{}}
	s.wg.Go(s.sweep)
	return s, nil
}

// Close stops uploads and waits until they have returned. An upload stopped
// here is cleaned up when the next Store starts, together with the messages
// recorded for it.
//
// No slice starts once Close is called, and a slice being sent stops before
// it is posted unless all its bytes are read; one whose bytes are all read
// gets up to Options.SendGrace to be posted and recorded. Close interrupts
// it after that; should Telegram post it anyway, gramDAV never learns its
// message ID and the message is an orphan.
func (s *Store) Close() {
	s.stop()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	grace := time.NewTimer(s.o.SendGrace)
	defer grace.Stop()
	select {
	case <-done:
	case <-grace.C:
		s.o.Log.Warn("interrupted slices still being posted at shutdown; any that Telegram posts anyway are orphans",
			"grace", s.o.SendGrace)
		s.stopSends()
		<-done
	}
	s.stopSends()
}

// usable reports whether some connected Worker can write to c.
func (s *Store) usable(workers []*worker.Worker) func(channel.Channel) bool {
	return func(c channel.Channel) bool {
		for _, w := range workers {
			if _, ok := c.For(w.ID); ok {
				return true
			}
		}
		return false
	}
}

// place picks the storage channel for a new file and the format and file
// key to write it with.
func (s *Store) place(ctx context.Context) (channel.Channel, newContent, error) {
	workers := s.o.Schedule.Workers()
	if len(workers) == 0 {
		return channel.Channel{}, newContent{}, ErrNoWorker
	}
	ch, err := channel.Place(ctx, s.o.Pool, s.o.MaxMessages, s.usable(workers))
	if err != nil {
		return channel.Channel{}, newContent{}, err
	}
	c := newContent{format: tree.FormatPlain}
	if s.o.Encrypt {
		c.format = tree.FormatEncrypted
		c.key, c.sealedKey = encryption.NewFileKey(s.o.Key)
	}
	return ch, c, nil
}

// newContent is how new content is written.
type newContent struct {
	format    tree.Format
	key       *encryption.FileKey // nil: unencrypted
	sealedKey []byte
}

// storedSize is how many bytes n bytes of the content take in Telegram,
// and in the spool, from a segment boundary on: as many unencrypted, 16
// more per segment encrypted.
func (c newContent) storedSize(n int64) int64 {
	if c.key == nil {
		return n
	}
	return encryption.StoredSize(n)
}

// layout completes l, the slices of the content, with its format, key and
// SHA-1. The empty content stays the zero Layout.
func (c newContent) layout(l tree.Layout, sum []byte) tree.Layout {
	if l.Size == 0 {
		return tree.Layout{}
	}
	l.Format, l.FileKey, l.SHA1 = c.format, c.sealedKey, sum
	return l
}

// capacityError says that a Worker's slices cannot hold one encrypted
// segment.
func capacityError(w *worker.Worker) error {
	return fmt.Errorf("Worker %s: slice size %d is smaller than one encrypted segment (%d bytes)",
		w.Name, w.Limits().SliceSize, encryption.StoredSegmentSize)
}
