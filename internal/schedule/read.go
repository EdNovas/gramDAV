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

// Widen adds to the stream every other member of its channel that can
// serve it now: not flood-waited, and serving fewer streams than its
// read_streams. It does not wait. For multi-Worker reads.
func (rs *ReadStream) Widen() {
	s := rs.s
	m := members(s.o.Workers(), rs.ch)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if rs.closed {
		return
	}
	for _, w := range m {
		st := s.stateLocked(w)
		if !st.floodUntil.After(now) && st.reading < s.o.Config.ReadStreams(w.Name) && !slices.Contains(rs.held, w) {
			st.reading++
			rs.held = append(rs.held, w)
		}
	}
}

// Close lets go of the stream's Workers. Closing it again does nothing.
func (rs *ReadStream) Close() {
	s := rs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range rs.held {
		rs.letGoLocked(w)
	}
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
		if gone || s.stateLocked(w).floodUntil.After(now) {
			rs.letGoLocked(w)
			return true
		}
		return false
	})
	return slices.Clone(rs.held)
}

// take adds a Worker to the stream: of the members of its channel that are
// not flood-waited and serve fewer streams than their read_streams, one
// that serves the fewest. While every member is flood-waited, it waits in
// place (see ReadStream). While the others are all busy, it waits for one
// to become free, at most maxWait (then ErrNoWorkerFree).
func (rs *ReadStream) take(ctx context.Context) error {
	s := rs.s
	var deadline time.Time
	if rs.maxWait > 0 {
		deadline = time.Now().Add(rs.maxWait)
	}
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
		busy := false
		for _, w := range m {
			st := s.stateLocked(w)
			switch {
			case st.floodUntil.After(now):
				if first.IsZero() || st.floodUntil.Before(first) {
					first = st.floodUntil
				}
			case st.reading >= s.o.Config.ReadStreams(w.Name) || slices.Contains(rs.held, w):
				busy = true
			default:
				free = append(free, w)
			}
		}
		if len(free) > 0 {
			fewest := slices.MinFunc(free, func(a, b *worker.Worker) int {
				return s.stateLocked(a).reading - s.stateLocked(b).reading
			})
			free = slices.DeleteFunc(free, func(w *worker.Worker) bool {
				return s.stateLocked(w).reading > s.stateLocked(fewest).reading
			})
			w := free[rand.IntN(len(free))]
			s.stateLocked(w).reading++
			rs.held = append(rs.held, w)
			s.mu.Unlock()
			return nil
		}
		changed := s.changed
		s.mu.Unlock()
		var wake time.Duration
		if busy {
			// Wait for a stream to end, or a flood wait.
			if !deadline.IsZero() && !now.Before(deadline) {
				return fmt.Errorf("storage channel %q: %w", rs.ch.Title, ErrNoWorkerFree)
			}
			wake = pollInterval
			if !deadline.IsZero() {
				wake = min(wake, deadline.Sub(now))
			}
			if !first.IsZero() {
				wake = min(wake, first.Sub(now))
			}
		} else {
			// Every member is flood-waited.
			wake = first.Sub(now)
			if wake > s.o.MaxInPlaceWait {
				return fmt.Errorf("every Worker that can read storage channel %q waits for Telegram: %w",
					rs.ch.Title, &telegram.FloodWaitError{Duration: max(wake, time.Second)})
			}
		}
		t := time.NewTimer(wake)
		select {
		case <-t.C:
		case <-changed:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
		t.Stop()
	}
}

// letGoLocked ends w's service of the stream. s.mu must be held.
func (rs *ReadStream) letGoLocked(w *worker.Worker) {
	rs.s.stateLocked(w).reading--
	rs.s.broadcastLocked()
}
