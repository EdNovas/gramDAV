// Package schedule decides which Worker does each transfer (CONTEXT.md:
// 调度; spec: 限速与调度).
//
// Uploads ask for a [Slot] per slice ([Scheduler.Upload]): a Worker that is
// connected, a member of the storage channel, not flood-waited, and below
// its number of concurrent uploads (config worker.concurrent_uploads),
// preferably one below its daily cap (cap.go), else the first by name.
// When there is none, Upload waits.
//
// Flood waits: whoever gets one from Telegram reports it
// ([Scheduler.FloodWait], or [Slot.OnFloodWait] for uploads). The Worker then
// gets no task at all until the wait is over: no new upload slot, and
// [Scheduler.FloodedUntil] tells reads and background jobs to leave it
// alone. An upload whose Worker must wait at most Options.MaxInPlaceWait
// waits it out and goes on with the same Worker, sending nothing meanwhile
// ([Slot.Client]); a longer wait makes it fail with ErrFlooded, and the
// uploader sends the slice again with another Worker.
package schedule

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/channel"
	"gramdav/internal/config"
	"gramdav/internal/telegram"
	"gramdav/internal/worker"
)

// pollInterval bounds how long a waiting Upload goes without looking again,
// so that it notices Workers that connected meanwhile.
const pollInterval = time.Second

var (
	// ErrNoWorker means no connected Worker is a member of the storage
	// channel.
	ErrNoWorker = errors.New("no Worker is connected that could transfer the content")
	// ErrFlooded means an upload's Worker must wait for Telegram longer
	// than an upload waits in place; send the slice again with another
	// Worker.
	ErrFlooded = errors.New("the Worker must wait for Telegram longer than an upload waits in place")
	// ErrNoWorkerFree means every Worker that could take an upload stayed
	// busy or flood-waited for UploadOptions.MaxWait.
	ErrNoWorkerFree = errors.New("every Worker that could take the upload is busy or waiting for Telegram; try again")
)

// Options are what a Scheduler needs.
type Options struct {
	// Workers returns the Workers that can be used now
	// (worker.Manager.Workers).
	Workers func() []*worker.Worker
	// Pool keeps what each Worker uploaded today.
	Pool *pgxpool.Pool
	// Config gives each Worker's concurrent uploads and daily cap, and
	// the time zone of a day.
	Config config.Config
	// MaxInPlaceWait is the longest flood wait an upload waits out with
	// the same Worker; default DefaultMaxInPlaceWait.
	MaxInPlaceWait time.Duration
	// Now is the clock of days; default time.Now. Flood waits go by
	// real time.
	Now func() time.Time
	Log *slog.Logger
}

// DefaultMaxInPlaceWait is the default of Options.MaxInPlaceWait (spec:
// 4 minutes).
const DefaultMaxInPlaceWait = 4 * time.Minute

// Scheduler hands out Workers. Its methods are safe for concurrent use.
type Scheduler struct {
	o Options

	mu sync.Mutex
	// changed is closed and replaced whenever a Worker may have become
	// free.
	changed chan struct{}
	state   map[int64]*state // by Worker ID
}

// state is what the Scheduler knows of one Worker.
type state struct {
	uploading int // slices being uploaded
	// floodUntil is when the Worker's last flood wait ends.
	floodUntil time.Time
	// uploaded is how many bytes the Worker uploaded on day.
	day      time.Time
	uploaded int64
}

// New returns a Scheduler that knows what the Workers uploaded today.
func New(ctx context.Context, o Options) (*Scheduler, error) {
	if o.MaxInPlaceWait <= 0 {
		o.MaxInPlaceWait = DefaultMaxInPlaceWait
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	s := &Scheduler{o: o, changed: make(chan struct{}), state: map[int64]*state{}}
	if err := s.loadUsage(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Workers returns the Workers that can be used now.
func (s *Scheduler) Workers() []*worker.Worker { return s.o.Workers() }

// MaxInPlaceWait is the longest flood wait a transfer waits out with the
// same Worker (spec: 4 minutes, for uploads and for reads alike).
func (s *Scheduler) MaxInPlaceWait() time.Duration { return s.o.MaxInPlaceWait }

// FloodWait records that Telegram asked w to wait d: w gets no task until
// then.
func (s *Scheduler) FloodWait(w *worker.Worker, d time.Duration) {
	until := time.Now().Add(d)
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.stateLocked(w); until.After(st.floodUntil) {
		st.floodUntil = until
	}
}

// FloodedUntil returns when w's flood wait ends. It is in the past, or
// zero, when w is not waiting.
func (s *Scheduler) FloodedUntil(w *worker.Worker) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateLocked(w).floodUntil
}

// Available returns the connected Workers that are members of ch and not
// flood-waited, ordered by name.
func (s *Scheduler) Available(ch channel.Channel) []*worker.Worker {
	m := members(s.o.Workers(), ch)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(m, func(w *worker.Worker) bool { return s.stateLocked(w).floodUntil.After(now) })
}

// Read returns a Worker to read from ch with, and ch as it sees it: one of
// Available, at random. When every member is flood-waited it fails with an
// error wrapping a *telegram.FloodWaitError that lasts until the first
// one's wait ends; without a connected member, with ErrNoWorker.
func (s *Scheduler) Read(ch channel.Channel) (*worker.Worker, telegram.Channel, error) {
	if free := s.Available(ch); len(free) > 0 {
		w := free[rand.IntN(len(free))]
		tc, _ := ch.For(w.ID)
		return w, tc, nil
	}
	m := members(s.o.Workers(), ch)
	if len(m) == 0 {
		return nil, telegram.Channel{}, ErrNoWorker
	}
	var first time.Time
	for _, w := range m {
		if until := s.FloodedUntil(w); first.IsZero() || until.Before(first) {
			first = until
		}
	}
	return nil, telegram.Channel{}, fmt.Errorf("every Worker that can read storage channel %q waits for Telegram: %w",
		ch.Title, &telegram.FloodWaitError{Duration: max(time.Until(first), time.Second)})
}

// Member returns the first Worker by name that is a member of ch, is not
// flood-waited and that skip (if not nil) does not reject, and ch as it
// sees it; for background jobs, such as deleting messages. While every
// such Worker is flood-waited it waits, until ctx ends. Without one
// connected it fails with ErrNoWorker.
func (s *Scheduler) Member(ctx context.Context, ch channel.Channel, skip func(*worker.Worker) bool) (*worker.Worker, telegram.Channel, error) {
	for {
		m := members(s.o.Workers(), ch)
		if skip != nil {
			m = slices.DeleteFunc(m, skip)
		}
		if len(m) == 0 {
			return nil, telegram.Channel{}, ErrNoWorker
		}
		now := time.Now()
		wake := pollInterval
		s.mu.Lock()
		for _, w := range m {
			until := s.stateLocked(w).floodUntil
			if !until.After(now) {
				s.mu.Unlock()
				tc, _ := ch.For(w.ID)
				return w, tc, nil
			}
			wake = min(wake, until.Sub(now))
		}
		s.mu.Unlock()
		t := time.NewTimer(wake)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, telegram.Channel{}, ctx.Err()
		}
	}
}

// Slot is a Worker's turn to upload one slice to a storage channel. Release
// it when the slice is done.
type Slot struct {
	s      *Scheduler
	ctx    context.Context
	Worker *worker.Worker
	// Channel is the storage channel as the Worker sees it.
	Channel telegram.Channel
	once    sync.Once
	// sent counts the bytes of the parts Telegram accepted.
	sent atomic.Int64
}

// UploadOptions tune Upload.
type UploadOptions struct {
	// MaxWait bounds how long Upload waits for a free Worker, after which
	// it fails with ErrNoWorkerFree; 0 means as long as ctx lasts.
	MaxWait time.Duration
	// Skip are Workers not to use, such as one that just failed.
	Skip []*worker.Worker
}

// Upload returns a slot to upload a slice to ch with. It waits while every
// Worker that is a member of ch is busy or flood-waited, until ctx ends;
// ctx also ends the slot's waits in place. Without a connected member it
// fails at once with ErrNoWorker.
func (s *Scheduler) Upload(ctx context.Context, ch channel.Channel, o UploadOptions) (*Slot, error) {
	var deadline <-chan time.Time
	if o.MaxWait > 0 {
		t := time.NewTimer(o.MaxWait)
		defer t.Stop()
		deadline = t.C
	}
	for {
		members := slices.DeleteFunc(members(s.o.Workers(), ch), func(w *worker.Worker) bool {
			return slices.ContainsFunc(o.Skip, func(skip *worker.Worker) bool { return skip.ID == w.ID })
		})
		if len(members) == 0 {
			return nil, ErrNoWorker
		}
		now := time.Now()
		today := s.today()
		s.mu.Lock()
		if w := s.pickLocked(members, now, today); w != nil {
			s.stateLocked(w).uploading++
			s.mu.Unlock()
			tc, _ := ch.For(w.ID)
			return &Slot{s: s, ctx: ctx, Worker: w, Channel: tc}, nil
		}
		wake := pollInterval
		for _, w := range members {
			if until := s.stateLocked(w).floodUntil; until.After(now) {
				wake = min(wake, until.Sub(now))
			}
		}
		changed := s.changed
		s.mu.Unlock()
		t := time.NewTimer(wake)
		select {
		case <-t.C:
		case <-changed:
		case <-deadline:
			t.Stop()
			return nil, ErrNoWorkerFree
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
		t.Stop()
	}
}

// pickLocked returns the Worker of members that takes the next slice, or
// nil if all are busy or flood-waited: of the free ones, those below their
// daily cap first, then those with fewer slices in progress, then by name.
func (s *Scheduler) pickLocked(members []*worker.Worker, now, today time.Time) *worker.Worker {
	var free []*worker.Worker
	for _, w := range members {
		st := s.stateLocked(w)
		if st.uploading < s.o.Config.ConcurrentUploads(w.Name) && !st.floodUntil.After(now) {
			free = append(free, w)
		}
	}
	if len(free) == 0 {
		return nil
	}
	capped := func(w *worker.Worker) int {
		if s.cappedLocked(w, today) {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(free, func(a, b *worker.Worker) int {
		return cmp.Or(
			cmp.Compare(capped(a), capped(b)),
			cmp.Compare(s.stateLocked(a).uploading, s.stateLocked(b).uploading),
			strings.Compare(a.Name, b.Name))
	})
	return free[0]
}

// Release ends the slot, and counts what it uploaded toward its Worker's
// daily cap. Releasing it again does nothing.
func (sl *Slot) Release() {
	sl.once.Do(func() {
		s := sl.s
		s.addUploaded(sl.Worker, sl.sent.Load())
		s.mu.Lock()
		s.stateLocked(sl.Worker).uploading--
		s.broadcastLocked()
		s.mu.Unlock()
	})
}

// OnFloodWait is the telegram.UploadOptions.OnFloodWait of an upload with
// the slot: it records the flood wait, and returns nil (send again, after
// waiting in place: see Client) if it is short enough, else an error
// wrapping ErrFlooded.
func (sl *Slot) OnFloodWait(ctx context.Context, f *telegram.FloodWaitError) error {
	sl.s.FloodWait(sl.Worker, f.Duration)
	if f.Duration > sl.s.o.MaxInPlaceWait {
		return sl.flooded(f.Duration)
	}
	return nil
}

func (sl *Slot) flooded(left time.Duration) error {
	return fmt.Errorf("Worker %s: %w (%v left)", sl.Worker.Name, ErrFlooded, left.Round(time.Second))
}

// Client is the slot's Worker's Telegram client for uploading: before it
// sends anything, it waits out the Worker's flood wait, or fails with
// ErrFlooded when that is longer than an upload waits in place. It counts
// what it uploads for the daily cap.
func (sl *Slot) Client() telegram.Client {
	return &uploadClient{Client: sl.Worker.Client(), slot: sl}
}

type uploadClient struct {
	telegram.Client
	slot *Slot
}

func (c *uploadClient) SaveFilePart(ctx context.Context, p telegram.FilePart) error {
	if err := c.slot.waitInPlace(ctx); err != nil {
		return err
	}
	err := c.Client.SaveFilePart(ctx, p)
	if err == nil {
		c.slot.sent.Add(int64(len(p.Bytes)))
	}
	return err
}

func (c *uploadClient) SendDocument(ctx context.Context, ch telegram.Channel, f telegram.UploadedFile) (telegram.Message, error) {
	if err := c.slot.waitInPlace(ctx); err != nil {
		return telegram.Message{}, err
	}
	return c.Client.SendDocument(ctx, ch, f)
}

// waitInPlace waits until the slot's Worker's flood wait is over.
func (sl *Slot) waitInPlace(ctx context.Context) error {
	left := time.Until(sl.s.FloodedUntil(sl.Worker))
	if left <= 0 {
		return nil
	}
	if left > sl.s.o.MaxInPlaceWait {
		return sl.flooded(left)
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(sl.ctx, stop)()
	t := time.NewTimer(left)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Scheduler) stateLocked(w *worker.Worker) *state {
	st := s.state[w.ID]
	if st == nil {
		st = &state{}
		s.state[w.ID] = st
	}
	return st
}

func (s *Scheduler) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// members returns the Workers of ws that are members of ch.
func members(ws []*worker.Worker, ch channel.Channel) []*worker.Worker {
	var m []*worker.Worker
	for _, w := range ws {
		if _, ok := ch.For(w.ID); ok {
			m = append(m, w)
		}
	}
	return m
}
