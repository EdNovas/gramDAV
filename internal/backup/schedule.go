package backup

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gramdav/internal/config"
)

// Scheduler runs backups inside serve: one every cfg.Interval, counted from
// the newest backup in the directory, so that restarting serve neither skips
// nor repeats backups. Failures are logged and kept in [Status]; serve goes on.
type Scheduler struct {
	databaseURL string
	cfg         config.Backup
	log         *slog.Logger

	mu     sync.Mutex
	status Status
}

// Status is what the Scheduler knows about backups, for health and metrics.
type Status struct {
	// Off means backups are turned off ([backup] enabled = false).
	Off bool
	// LastSuccess is when the newest backup started, LastFile its path.
	// Both are zero before the first backup.
	LastSuccess time.Time
	LastFile    string
	// LastFailure is when the last failed backup failed, LastError why. A
	// failure is current while LastFailure is after LastSuccess.
	LastFailure time.Time
	LastError   string
	// Next is when the next backup is due.
	Next time.Time
}

// Failing reports whether the last backup attempt failed.
func (s Status) Failing() bool { return s.LastError != "" && s.LastFailure.After(s.LastSuccess) }

// String is the status as one line for /healthz.
func (s Status) String() string {
	at := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	switch {
	case s.Off:
		return "backup: off ([backup] enabled = false): losing the database loses every file"
	case s.Failing():
		last := "never"
		if !s.LastSuccess.IsZero() {
			last = at(s.LastSuccess) + " (" + filepath.Base(s.LastFile) + ")"
		}
		return fmt.Sprintf("backup: FAILED at %s: %s; last backup %s; next attempt at %s", at(s.LastFailure), s.LastError, last, at(s.Next))
	case s.LastSuccess.IsZero():
		return "backup: none yet, first at " + at(s.Next)
	}
	return fmt.Sprintf("backup: last at %s (%s), next at %s", at(s.LastSuccess), filepath.Base(s.LastFile), at(s.Next))
}

// NewScheduler returns a Scheduler for backups of the database at
// databaseURL into cfg.Dir, unless cfg.Enabled is false.
func NewScheduler(databaseURL string, cfg config.Backup, log *slog.Logger) *Scheduler {
	s := &Scheduler{databaseURL: databaseURL, cfg: cfg, log: log}
	if !cfg.Enabled {
		s.status.Off = true
		return s
	}
	s.status.Next = time.Now()
	return s
}

// Status returns the current status, including backups made meanwhile by
// `gramdav backup`.
func (s *Scheduler) Status() Status {
	if s.cfg.Enabled {
		s.noteNewest()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// Run makes backups when they are due until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	if !s.cfg.Enabled {
		s.log.Warn("metadata backups are off ([backup] enabled = false): losing the database loses every file")
		return
	}
	for {
		t := time.NewTimer(time.Until(s.Status().Next))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		// A backup made meanwhile by `gramdav backup` moved this one.
		if time.Now().Before(s.Status().Next) {
			continue
		}
		s.backup(ctx)
	}
}

// backup makes one backup and records the outcome.
func (s *Scheduler) backup(ctx context.Context) {
	res, err := Run(ctx, s.databaseURL, s.cfg)
	if ctx.Err() != nil {
		return // shutting down
	}
	now := time.Now()
	s.mu.Lock()
	if res.File != "" {
		s.status.LastSuccess, s.status.LastFile = res.Started, res.File
	}
	s.status.Next = now.Add(time.Duration(s.cfg.Interval))
	if res.File != "" {
		s.status.Next = res.Started.Add(time.Duration(s.cfg.Interval))
	}
	if err != nil {
		s.status.LastFailure, s.status.LastError = now, err.Error()
	}
	next := s.status.Next
	s.mu.Unlock()

	if res.File != "" {
		s.log.Info("metadata backup written", "file", res.File, "bytes", res.Size, "next", next)
		for _, p := range res.Deleted {
			s.log.Info("deleted old metadata backup", "file", p, "retention", s.cfg.Retention.String())
		}
	}
	if err != nil {
		s.log.Error("metadata backup failed", "err", err, "next_attempt", next)
	}
}

// noteNewest records the newest backup in the directory, if it is newer than
// the last one known, and moves the next backup to an interval after it.
func (s *Scheduler) noteNewest() {
	file, started, err := newest(s.cfg.Dir)
	if err != nil || file == "" {
		return // Run reports a missing or unreadable directory
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !started.After(s.status.LastSuccess) {
		return
	}
	s.status.LastSuccess, s.status.LastFile = started, file
	if next := started.Add(time.Duration(s.cfg.Interval)); next.After(s.status.Next) {
		s.status.Next = next
	}
}

// newest returns the path and start time of the newest complete backup in
// dir, or "" when there is none.
func newest(dir string) (string, time.Time, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", time.Time{}, err
	}
	var file string
	var latest time.Time
	for _, e := range entries {
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil || m[2] != "" || !e.Type().IsRegular() {
			continue
		}
		if at, err := time.Parse(timeFormat, m[1]); err == nil && at.After(latest) {
			file, latest = filepath.Join(dir, e.Name()), at
		}
	}
	return file, latest, nil
}
