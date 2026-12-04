// Package backup backs gramDAV's metadata up with pg_dump (ADR-0003:
// PostgreSQL is the only authority, backed up locally only).
//
// A backup is one file in the configured directory, in pg_dump's custom
// format, named gramdav-YYYYMMDDTHHMMSSZ.dump after the UTC time it started.
// docs/restore.md tells admins how to restore one. [Run] makes one backup;
// [Scheduler] runs them periodically inside serve.
package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gramdav/internal/config"
)

// timeFormat is the time in a backup's file name.
const timeFormat = "20060102T150405Z"

// Result describes a backup that was written.
type Result struct {
	// File is the backup's path.
	File string
	// Size is its size in bytes.
	Size int64
	// Started is when pg_dump started, the time in the file name.
	Started time.Time
	// Deleted lists the paths of old backups deleted afterwards.
	Deleted []string
}

// Run makes one backup of the database at databaseURL into cfg.Dir and then
// deletes the backups older than cfg.Retention, and what interrupted backups
// that old left behind. A failed backup deletes nothing. When deleting fails,
// Run returns the backup it made together with the error.
func Run(ctx context.Context, databaseURL string, cfg config.Backup) (Result, error) {
	res, err := dump(ctx, databaseURL, cfg)
	if err != nil {
		return res, err
	}
	res.Deleted, err = prune(cfg.Dir, res.Started.Add(-time.Duration(cfg.Retention)))
	return res, err
}

// fileName matches the files backups leave in the backup directory: complete
// backups and the partial files of running or interrupted ones.
var fileName = regexp.MustCompile(`^gramdav-(\d{8}T\d{6}Z)\.dump(\.partial-[0-9]+)?$`)

// prune deletes the backups in dir that started before cutoff.
func prune(dir string, cutoff time.Time) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("delete old backups: %w", err)
	}
	var deleted []string
	var errs []error
	for _, e := range entries {
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		at, err := time.Parse(timeFormat, m[1])
		if err != nil || !at.Before(cutoff) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		deleted = append(deleted, p)
	}
	if err := errors.Join(errs...); err != nil {
		return deleted, fmt.Errorf("delete old backups: %w", err)
	}
	return deleted, nil
}

// dump runs pg_dump into a new backup file.
func dump(ctx context.Context, databaseURL string, cfg config.Backup) (Result, error) {
	started := time.Now().UTC().Truncate(time.Second)
	name := "gramdav-" + started.Format(timeFormat) + ".dump"
	if err := checkDir(cfg.Dir); err != nil {
		return Result{}, err
	}
	f, err := os.CreateTemp(cfg.Dir, name+".partial-*")
	if err != nil {
		return Result{}, fmt.Errorf("create backup file: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			f.Close()
			os.Remove(f.Name())
		}
	}()

	conn, password := splitPassword(databaseURL)
	cmd := exec.CommandContext(ctx, cfg.PgDump, "--format=custom", "--no-password", "--dbname="+conn)
	if password != "" {
		cmd.Env = append(os.Environ(), "PGPASSWORD="+password)
	}
	cmd.Stdout = f
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return Result{}, fmt.Errorf("pg_dump: %w%s", err, describe(stderr.String()))
	}
	if err := f.Sync(); err != nil {
		return Result{}, fmt.Errorf("write backup file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		return Result{}, err
	}
	if err := f.Close(); err != nil {
		return Result{}, fmt.Errorf("write backup file: %w", err)
	}
	path := filepath.Join(cfg.Dir, name)
	if err := os.Rename(f.Name(), path); err != nil {
		return Result{}, fmt.Errorf("write backup file: %w", err)
	}
	committed = true
	return Result{File: path, Size: info.Size(), Started: started}, nil
}

// checkDir fails unless dir is an existing directory.
func checkDir(dir string) error {
	if dir == "" {
		return errors.New("no backup directory configured: set dir in the [backup] section")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("backup directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("backup directory %s is not a directory", dir)
	}
	return nil
}

// describe turns pg_dump's standard error into one line to append to an
// error.
func describe(stderr string) string {
	s := strings.Join(strings.Fields(stderr), " ")
	if s == "" {
		return ""
	}
	const max = 500
	if len(s) > max {
		s = "..." + s[len(s)-max:]
	}
	return ": " + s
}
