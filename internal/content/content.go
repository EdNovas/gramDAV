// Package content moves file content between WebDAV requests and storage
// channels. Writing cuts a file into slices and uploads each as a document
// message ([Store.Put]); reading fetches byte ranges back ([Store.Open]).
// Which slices make up a file is recorded in the tree (tree.Layout); this
// package does the Telegram side.
//
// Writing: Put places the file in a storage channel (channel.Place), streams
// the request body to Telegram slice by slice while it arrives, and commits
// the file to the tree (tree.Store.PutFile) once Telegram has confirmed every
// slice. It never leaves a message behind that the database does not know
// about (ADR-0003): when an upload fails, the client gives up, or the commit
// fails, the slices already posted are deleted again.
//
// Reading: a File reads a range of a file in aligned blocks of
// telegram.MaxGetFileLimit and crops them. Any Worker can read any slice: it
// fetches the message with its own channel access hash, and fetches it again
// when the file reference has expired.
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
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/channel"
	"gramdav/internal/masterkey"
	"gramdav/internal/tree"
	"gramdav/internal/worker"
)

// DefaultWait is the default of Options.Wait.
const DefaultWait = 4 * time.Minute

// Options are what a Store needs.
type Options struct {
	Tree *tree.Store
	Pool *pgxpool.Pool
	// Workers returns the Workers that can be used now (worker.Manager.Workers).
	Workers func() []*worker.Worker
	// MaxMessages is config channels.max_messages.
	MaxMessages int64
	// Wait is how long a request waits for Telegram to confirm an upload
	// before it answers 503; default DefaultWait. rclone gives up on a
	// request after 5 minutes without response headers.
	Wait time.Duration
	// Key is the master key, which seals file keys.
	Key masterkey.Key
	// Encrypt makes new content encrypted (config encryption.enabled).
	Encrypt bool
	Log     *slog.Logger
}

// Store reads and writes file content.
type Store struct {
	o Options

	// bg outlives requests: uploads a client gave up on still finish, so
	// that their messages can be deleted.
	bg   context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup
}

// Errors returned by Store methods, besides tree errors.
var (
	// ErrNoWorker means no Worker is connected that could do the transfer.
	ErrNoWorker = errors.New("no Worker is connected that could transfer the content")
	// ErrSliceLost means a slice's message no longer exists or holds no
	// document.
	ErrSliceLost = errors.New("a slice of the file is lost from its storage channel")
)

// New returns a Store. Close it when done.
func New(o Options) *Store {
	if o.Wait <= 0 {
		o.Wait = DefaultWait
	}
	bg, stop := context.WithCancel(context.Background())
	return &Store{o: o, bg: bg, stop: stop}
}

// Close stops uploads that clients no longer wait for and waits until they
// have returned.
//
// TODO(05): an upload stopped here may already have posted slices that are
// then never deleted; 05 records uploads in the database and cleans up after
// a restart.
func (s *Store) Close() {
	s.stop()
	s.wg.Wait()
}

// pickWorker returns a Worker that is a member of c, chosen at random, and c
// as it sees it.
//
// TODO(06): scheduling replaces this.
func (s *Store) pickWorker(c channel.Channel) (*worker.Worker, error) {
	var members []*worker.Worker
	for _, w := range s.o.Workers() {
		if _, ok := c.For(w.ID); ok {
			members = append(members, w)
		}
	}
	if len(members) == 0 {
		return nil, ErrNoWorker
	}
	return members[rand.IntN(len(members))], nil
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
