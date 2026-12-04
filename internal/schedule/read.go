package schedule

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"gramdav/internal/channel"
	"gramdav/internal/telegram"
	"gramdav/internal/worker"
)

// Reads (spec: 读取). A read stream (one GET) holds the Workers that fetch
// its blocks: one at a time, or, for multi-Worker reads, every one it can
// get ([ReadStream.Widen]). A flood-waited Worker gets no reads: the stream
// lets it go and takes another at once. When every Worker that could take
// it is flood-waited, it waits in place if the first wait ends within
// Options.MaxInPlaceWait, and fails with the flood wait otherwise.
//
// Reads take no upload slot and do not count toward the daily cap.

// ReadStream is a read stream's hold on Workers. Its methods are safe for
// concurrent use.
type ReadStream struct {
	s       *Scheduler
	ch      channel.Channel
	maxWait time.Duration

	// mu serializes taking a Worker; err is the error that failed it,
	// which ends the stream.
	mu  sync.Mutex
	err error

	// held and closed are guarded by s.mu.
	held   []*worker.Worker
	closed bool
}

// errStreamClosed is what a closed stream's Workers fails with.
var errStreamClosed = errors.New("the read stream is closed")

// ReadStream starts a read stream from ch with one Worker: a member of ch
// that is not flood-waited. While every member is flood-waited, it waits in
// place if the first wait ends within Options.MaxInPlaceWait, else it fails
// with an error wrapping a *telegram.FloodWaitError that lasts until then.
// Without a connected member it fails with ErrNoWorker. ctx bounds the
// waiting. Close the stream when done.
func (s *Scheduler) ReadStream(ctx context.Context, ch channel.Channel, maxWait time.Duration) (*ReadStream, error) {
	rs := &ReadStream{s: s, ch: ch, maxWait: maxWait}
	if err := rs.take(ctx); err != nil {
		return nil, err
	}
	return rs, nil
}

// Workers returns the Workers the stream holds. It lets go of those that
// are flood-waited or no longer connected; when none is left, it takes
// another first, waiting as ReadStream does. Once taking one failed, the
// stream is over: Workers keeps failing with that error.
func (rs *ReadStream) Workers(ctx context.Context) ([]*worker.Worker, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.err != nil {
		return nil, rs.err
	}
	if ws := rs.usable(); len(ws) > 0 {
		return ws, nil
	}
	if err := rs.take(ctx); err != nil {
		if ctx.Err() == nil {
			rs.err = err
		}
		return nil, err
	}
	return rs.usable(), nil
}

// Close lets go of the stream's Workers. Closing it again does nothing.
func (rs *ReadStream) Close() {
	s := rs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	rs.held, rs.closed = nil, true
}

// usable lets go of the held Workers that are flood-waited or gone, and
// returns the others.
func (rs *ReadStream) usable() []*worker.Worker {
	s := rs.s
	connected := s.o.Workers()
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	rs.held = slices.DeleteFunc(rs.held, func(w *worker.Worker) bool {
		gone := !slices.ContainsFunc(connected, func(c *worker.Worker) bool { return c.ID == w.ID })
		return gone || s.stateLocked(w).floodUntil.After(now)
	})
	return slices.Clone(rs.held)
}

// take adds a Worker to the stream, waiting while every member is
// flood-waited (see ReadStream).
func (rs *ReadStream) take(ctx context.Context) error {
	s := rs.s
	for {
		m := members(s.o.Workers(), rs.ch)
		if len(m) == 0 {
			return ErrNoWorker
		}
		now := time.Now()
		s.mu.Lock()
		if rs.closed {
			s.mu.Unlock()
			return errStreamClosed
		}
		var free []*worker.Worker
		var first time.Time // when the first flood wait ends
		for _, w := range m {
			if until := s.stateLocked(w).floodUntil; until.After(now) {
				if first.IsZero() || until.Before(first) {
					first = until
				}
				continue
			}
			free = append(free, w)
		}
		if len(free) > 0 {
			w := free[rand.IntN(len(free))]
			rs.held = append(rs.held, w)
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		left := first.Sub(now)
		if left > s.o.MaxInPlaceWait {
			return fmt.Errorf("every Worker that can read storage channel %q waits for Telegram: %w",
				rs.ch.Title, &telegram.FloodWaitError{Duration: max(left, time.Second)})
		}
		t := time.NewTimer(left)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}
