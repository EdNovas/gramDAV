package schedule

import (
	"context"
	"fmt"
	"time"

	"gramdav/internal/channel"
	"gramdav/internal/telegram"
	"gramdav/internal/worker"
)

// Background calls call, a background job's request about ch, with the
// member Worker that Member picks (skip as there). When Telegram answers
// with a flood wait, Background tells the scheduler, so that the Worker gets
// no other task meanwhile, waits it out and calls again: a background job
// is in no hurry, and spreading its requests over more Workers would only
// get those flood waits too, which reads and uploads would then run into.
// It returns the Worker of the last call, if any, and that call's error.
func (s *Scheduler) Background(ctx context.Context, ch channel.Channel, skip func(*worker.Worker) bool,
	call func(*worker.Worker, telegram.Channel) error) (*worker.Worker, error) {
	for {
		w, tc, err := s.Member(ctx, ch, skip)
		if err != nil {
			return nil, err
		}
		err = call(w, tc)
		f, flood := telegram.AsFloodWait(err)
		if !flood {
			return w, err
		}
		s.FloodWait(w, f)
		s.o.Log.Info("Telegram asks a background job to wait", "worker", w.Name, "channel", ch.Title, "wait", f.Duration)
		t := time.NewTimer(f.Duration)
		select {
		case <-ctx.Done():
			t.Stop()
			return w, ctx.Err()
		case <-t.C:
		}
	}
}

// DeleteMessages deletes the messages ids of ch, up to
// telegram.MaxMessagesPerCall at a time, with Background.
func (s *Scheduler) DeleteMessages(ctx context.Context, ch channel.Channel, ids []int) error {
	for len(ids) > 0 {
		batch := ids[:min(len(ids), telegram.MaxMessagesPerCall)]
		w, err := s.Background(ctx, ch, nil, func(w *worker.Worker, tc telegram.Channel) error {
			return w.Client().DeleteMessages(ctx, tc, batch)
		})
		if err != nil && w != nil {
			return fmt.Errorf("Worker %s: delete messages: %w", w.Name, err)
		}
		if err != nil {
			return err
		}
		ids = ids[len(batch):]
	}
	return nil
}
