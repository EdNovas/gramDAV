package schedule

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"gramdav/internal/worker"
)

// Daily caps (CONTEXT.md: 每日上限). Every byte a Worker uploads (each
// upload part Telegram accepted) counts toward its cap for the day, in
// memory and in the worker_uploads table, so that a restart keeps the
// count. A day is a calendar day in config worker.daily_cap_timezone.
//
// The cap is soft: slices go to Workers under their cap, also when that
// means waiting for one to be free, but when every Worker that is not
// flood-waited is over it, uploads in progress and plain PUTs go on with
// them; only new chunked uploads are refused ([Scheduler.CapReached]).

// today returns the current day: its date at midnight UTC.
func (s *Scheduler) today() time.Time {
	y, m, d := s.o.Now().In(s.o.Config.DailyCapLocation()).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// loadUsage reads what the Workers uploaded today.
func (s *Scheduler) loadUsage(ctx context.Context) error {
	day := s.today()
	rows, err := s.o.Pool.Query(ctx, "SELECT worker_id, bytes FROM worker_uploads WHERE day = $1", day)
	if err != nil {
		return fmt.Errorf("read today's uploads of the Workers: %w", err)
	}
	var id, n int64
	_, err = pgx.ForEachRow(rows, []any{&id, &n}, func() error {
		s.state[id] = &state{day: day, uploaded: n}
		return nil
	})
	if err != nil {
		return fmt.Errorf("read today's uploads of the Workers: %w", err)
	}
	return nil
}

// uploadedLocked returns what w uploaded today.
func (s *Scheduler) uploadedLocked(w *worker.Worker, today time.Time) int64 {
	st := s.stateLocked(w)
	if !st.day.Equal(today) {
		st.day, st.uploaded = today, 0
	}
	return st.uploaded
}

// cappedLocked reports whether w has reached its daily cap.
func (s *Scheduler) cappedLocked(w *worker.Worker, today time.Time) bool {
	return s.uploadedLocked(w, today) >= int64(s.o.Config.DailyCap(w.Name))
}

// CapReached reports whether every connected Worker has reached its daily
// cap. New chunked uploads are refused then.
func (s *Scheduler) CapReached() bool {
	ws := s.o.Workers()
	today := s.today()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range ws {
		if !s.cappedLocked(w, today) {
			return false
		}
	}
	return len(ws) > 0
}

// addUploaded counts n bytes w uploaded today.
func (s *Scheduler) addUploaded(w *worker.Worker, n int64) {
	if n <= 0 {
		return
	}
	today := s.today()
	s.mu.Lock()
	s.uploadedLocked(w, today)
	s.stateLocked(w).uploaded += n
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.o.Pool.Exec(ctx, `INSERT INTO worker_uploads (worker_id, day, bytes) VALUES ($1, $2, $3)
		ON CONFLICT (worker_id, day) DO UPDATE SET bytes = worker_uploads.bytes + EXCLUDED.bytes`, w.ID, today, n)
	if err != nil {
		s.o.Log.Error("could not record what a Worker uploaded; its daily cap counts it only until gramDAV restarts",
			"worker", w.Name, "bytes", n, "err", err)
	}
}
