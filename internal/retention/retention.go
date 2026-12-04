// Package retention purges content whose retention period is over.
//
// Content that a file loses (deleted, overwritten, or replaced by a MOVE)
// is retired by the tree (tree.retire) and stays in its storage channel for
// the retention period, restorable with `gramdav restore`. A [Purger],
// running in serve, then removes it for good: it marks the expired content
// as being purged (tree.Store.StartPurge), which makes it unrestorable,
// deletes its slice messages, and only then deletes its records
// (tree.Store.Purged). If the purge is interrupted, by a restart for
// example, the next run finishes the content still marked; deleting a
// message twice is harmless. So no message is ever left that the database
// does not know (ADR-0003), and a record whose message is gone is never
// restorable.
//
// When Telegram asks to wait while deleting, the Purger waits on its own
// goroutine and tries again; reads and writes go on meanwhile.
package retention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/channel"
	"gramdav/internal/telegram"
	"gramdav/internal/tree"
	"gramdav/internal/worker"
)

// batchSize is how many contents a purge handles at a time.
const batchSize = 1000

// Options are what a Purger needs.
type Options struct {
	Tree *tree.Store
	Pool *pgxpool.Pool
	// Workers returns the Workers that can be used now
	// (worker.Manager.Workers).
	Workers func() []*worker.Worker
	// Period is the retention period (config retention.days).
	Period time.Duration
	// Now is the clock; default time.Now.
	Now func() time.Time
	Log *slog.Logger
}

// Purger purges content whose retention period is over.
type Purger struct{ o Options }

// New returns a Purger.
func New(o Options) *Purger {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Purger{o: o}
}

// Run purges right away, to finish a purge a restart interrupted, and then
// every interval until ctx is done.
func (p *Purger) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := p.Purge(ctx); err != nil && ctx.Err() == nil {
			p.o.Log.Error("purge of content past its retention period failed; retrying later", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Purge purges the content retired at least the retention period ago, and
// finishes purges started earlier. Content whose messages cannot be deleted
// now (no Worker, Telegram errors) stays marked for the next run.
func (p *Purger) Purge(ctx context.Context) error {
	if _, err := p.o.Tree.StartPurge(ctx, p.o.Now().Add(-p.o.Period)); err != nil {
		return err
	}
	var (
		after            int64
		purged, messages int
		errs             []error
	)
	for {
		batch, err := p.o.Tree.Purging(ctx, after, batchSize)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if len(batch) == 0 {
			break
		}
		after = batch[len(batch)-1].ID
		n, m, err := p.purge(ctx, batch)
		purged, messages = purged+n, messages+m
		if err != nil {
			errs = append(errs, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	if purged > 0 {
		p.o.Log.Info("purged content past its retention period", "contents", purged, "messages", messages)
	}
	return errors.Join(errs...)
}

// purge deletes the messages of batch, channel by channel and up to
// telegram.MaxMessagesPerCall at a time, and deletes the records of each
// content as soon as its messages are gone. It returns how many contents
// and messages it purged.
func (p *Purger) purge(ctx context.Context, batch []tree.Purging) (contents, messages int, err error) {
	channels, err := channel.ByID(ctx, p.o.Pool)
	if err != nil {
		return 0, 0, err
	}
	type message struct {
		content int64
		id      int
	}
	byChannel := map[int64][]message{}
	left := map[int64]int{} // messages per content not deleted yet
	var done []int64        // contents with no messages left
	for _, c := range batch {
		left[c.ID] = len(c.Messages)
		if len(c.Messages) == 0 {
			done = append(done, c.ID)
		}
		for _, l := range c.Messages {
			byChannel[l.ChannelID] = append(byChannel[l.ChannelID], message{c.ID, l.MessageID})
		}
	}
	finish := func() error {
		if err := p.o.Tree.Purged(ctx, done); err != nil {
			return err
		}
		contents += len(done)
		done = nil
		return nil
	}
	if err := finish(); err != nil {
		return contents, messages, err
	}
	var errs []error
	for _, chID := range slices.Sorted(maps.Keys(byChannel)) {
		msgs := byChannel[chID]
		ch, ok := channels[chID]
		if !ok {
			errs = append(errs, fmt.Errorf("storage channel %d is unknown", chID))
			continue
		}
		for len(msgs) > 0 {
			n := min(len(msgs), telegram.MaxMessagesPerCall)
			ids := make([]int, n)
			for i, m := range msgs[:n] {
				ids[i] = m.id
			}
			if err := p.delete(ctx, ch, ids); err != nil {
				errs = append(errs, fmt.Errorf("delete messages in storage channel %q: %w", ch.Title, err))
				break
			}
			messages += n
			for _, m := range msgs[:n] {
				if left[m.content]--; left[m.content] == 0 {
					done = append(done, m.content)
				}
			}
			msgs = msgs[n:]
			if err := finish(); err != nil {
				return contents, messages, errors.Join(append(errs, err)...)
			}
		}
	}
	return contents, messages, errors.Join(errs...)
}

// delete deletes the messages ids of ch with a Worker that is a member.
// When Telegram asks to wait, it waits and tries again.
//
// TODO(06): let the scheduler choose the Worker and learn of its flood
// waits.
func (p *Purger) delete(ctx context.Context, ch channel.Channel, ids []int) error {
	for {
		w, tc, err := member(p.o.Workers(), ch)
		if err != nil {
			return err
		}
		err = w.Client().DeleteMessages(ctx, tc, ids)
		f, ok := telegram.AsFloodWait(err)
		if !ok {
			if err != nil {
				return fmt.Errorf("Worker %s: %w", w.Name, err)
			}
			return nil
		}
		p.o.Log.Info("Telegram asks to wait before deleting more messages", "worker", w.Name, "channel", ch.Title, "wait", f.Duration)
		t := time.NewTimer(f.Duration)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// member returns the first connected Worker that is a member (and so an
// admin) of ch, and ch as it sees it.
func member(workers []*worker.Worker, ch channel.Channel) (*worker.Worker, telegram.Channel, error) {
	for _, w := range workers {
		if tc, ok := ch.For(w.ID); ok {
			return w, tc, nil
		}
	}
	return nil, telegram.Channel{}, errors.New("no connected Worker is a member")
}
