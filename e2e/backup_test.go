package e2e

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gramdav/internal/config"
	"gramdav/internal/gramdavtest"
	"gramdav/internal/testenv"
)

// withBackups makes the server back its database up into dir with the real
// pg_dump.
func withBackups(t *testing.T, dir string) gramdavtest.Option {
	t.Helper()
	pgDump := testenv.PgTool(t, "pg_dump")
	return gramdavtest.WithConfig(func(c *config.Config) {
		c.Backup.Enabled, c.Backup.Dir = true, dir
		c.Backup.PgDump = pgDump
	})
}

// runBackup runs `gramdav backup` for s's database with a config that backs
// up into dir with pgDump. s itself makes no backups, so none race with it.
func runBackup(t *testing.T, s *gramdavtest.Server, dir, pgDump string) (string, error) {
	t.Helper()
	cfg := s.Config
	cfg.Backup.Dir, cfg.Backup.PgDump = dir, pgDump
	path := filepath.Join(t.TempDir(), "gramdav.toml")
	if err := config.Write(path, cfg); err != nil {
		t.Fatal(err)
	}
	return s.CLI(t, "-config", path, "backup")
}

// backupName is the documented name of a backup file:
// gramdav-YYYYMMDDTHHMMSSZ.dump, the UTC time the backup started.
var backupName = regexp.MustCompile(`^gramdav-\d{8}T\d{6}Z\.dump$`)

// backupFiles lists the backup files in dir, oldest first.
func backupFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if backupName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names
}

// pgRestore restores a backup the way docs/restore.md tells admins to.
func pgRestore(t *testing.T, databaseURL, file string) {
	t.Helper()
	cmd := exec.Command(testenv.PgTool(t, "pg_restore"),
		"--dbname="+databaseURL, "--no-owner", "--single-transaction", "--exit-on-error", file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pg_restore: %v\n%s", err, out)
	}
}

func TestBackupRestoredIntoAnEmptyDatabaseServesTheSameFiles(t *testing.T) {
	backups := t.TempDir()
	s, alice, rc := startWithStorage(t, withSliceSize(testSliceSize))
	local := writeLocal(t, map[string][]byte{
		"media/film.mkv":     randomBytes(1, 3*testSliceSize+12345),
		"media/empty.txt":    nil,
		"docs/a/b/notes.txt": []byte("written before the backup\n"),
	})
	rc.MustRun(t, "copy", local, "alice:")

	if _, err := runBackup(t, s, backups, testenv.PgTool(t, "pg_dump")); err != nil {
		t.Fatalf("gramdav backup: %v", err)
	}
	files := backupFiles(t, backups)
	if len(files) != 1 {
		t.Fatalf("backup directory holds %v, want one backup", files)
	}

	restored := testenv.Database(t)
	pgRestore(t, restored, filepath.Join(backups, files[0]))
	r := s.Reopen(t, restored)

	rc2 := r.Rclone(t, alice)
	rc2.MustRun(t, "check", "--download", local, "alice:")
}

// plantBackup copies the backup file from into dir under the name of a
// backup that started at the given time.
func plantBackup(t *testing.T, dir, from string, at time.Time) string {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	name := "gramdav-" + at.UTC().Format("20060102T150405Z") + ".dump"
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestBackupDeletesBackupsOlderThanTheRetentionPeriodAndNothingElse(t *testing.T) {
	backups := t.TempDir()
	s := gramdavtest.Start(t)
	if _, err := runBackup(t, s, backups, testenv.PgTool(t, "pg_dump")); err != nil {
		t.Fatalf("gramdav backup: %v", err)
	}
	// Make the real backup look 13 days old, and copies of it older.
	first := filepath.Join(backups, backupFiles(t, backups)[0])
	now := time.Now()
	day := 24 * time.Hour
	kept := plantBackup(t, backups, first, now.Add(-13*day))
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	expired := plantBackup(t, backups, filepath.Join(backups, kept), now.Add(-15*day))
	expiredLongAgo := plantBackup(t, backups, filepath.Join(backups, kept), now.Add(-60*day))
	other := filepath.Join(backups, "notes.txt")
	if err := os.WriteFile(other, []byte("not a backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	// What a backup interrupted by a crash 15 days ago left behind.
	leftover := filepath.Join(backups, expired+".partial-123456")
	if err := os.WriteFile(leftover, []byte("half a dump"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runBackup(t, s, backups, testenv.PgTool(t, "pg_dump"))
	if err != nil {
		t.Fatalf("gramdav backup: %v", err)
	}

	files := backupFiles(t, backups)
	for _, gone := range []string{expired, expiredLongAgo} {
		if slices.Contains(files, gone) {
			t.Errorf("%s is older than the 14-day retention period but was kept; backups: %v", gone, files)
		}
		if !strings.Contains(out, gone) {
			t.Errorf("gramdav backup does not report deleting %s:\n%s", gone, out)
		}
	}
	if len(files) != 2 || !slices.Contains(files, kept) {
		t.Errorf("backups %v; want %s kept and a new one", files, kept)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("a file that is not a backup was touched: %v", err)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Errorf("the leftover of an interrupted backup older than the retention period is still there (%v)", err)
	}
}

func TestFailedBackupDeletesNoOldBackupAndLeavesNoFile(t *testing.T) {
	backups := t.TempDir()
	s := gramdavtest.Start(t)
	if _, err := runBackup(t, s, backups, testenv.PgTool(t, "pg_dump")); err != nil {
		t.Fatalf("gramdav backup: %v", err)
	}
	old := plantBackup(t, backups, filepath.Join(backups, backupFiles(t, backups)[0]), time.Now().Add(-30*24*time.Hour))

	if _, err := runBackup(t, s, backups, filepath.Join(t.TempDir(), "no-pg_dump")); err == nil {
		t.Fatal("gramdav backup with a missing pg_dump succeeded")
	}

	if files := backupFiles(t, backups); !slices.Contains(files, old) || len(files) != 2 {
		t.Errorf("after a failed backup the directory holds %v, want the 2 earlier backups", files)
	}
	if entries, _ := os.ReadDir(backups); len(entries) != 2 {
		t.Errorf("a failed backup left files behind: %v", entries)
	}
}

func withBackupInterval(d time.Duration) gramdavtest.Option {
	return gramdavtest.WithConfig(func(c *config.Config) { c.Backup.Interval = config.Duration(d) })
}

func health(t *testing.T, s *gramdavtest.Server) string {
	t.Helper()
	r := s.Do(t, "GET", "/healthz", nil, nil, "")
	if r.Status != http.StatusOK {
		t.Errorf("GET /healthz: status %d, want 200:\n%s", r.Status, r.Body)
	}
	return r.Body
}

func TestServeBacksUpAtStartWithoutARecentBackupAndThenEveryInterval(t *testing.T) {
	backups := t.TempDir()
	s := gramdavtest.Start(t, withBackups(t, backups), withBackupInterval(2*time.Second))

	eventually(t, "serve has made a backup", func() bool { return len(backupFiles(t, backups)) == 1 })
	first := backupFiles(t, backups)[0]
	eventually(t, "/healthz reports the backup", func() bool {
		return strings.Contains(health(t, s), "backup: last at ") && strings.Contains(health(t, s), first)
	})
	eventually(t, "serve has made a second backup", func() bool { return len(backupFiles(t, backups)) >= 2 })
}

func TestServeWaitsForTheIntervalAfterTheNewestBackupBeforeTheNext(t *testing.T) {
	backups := t.TempDir()
	recent := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	planted := "gramdav-" + recent.Format("20060102T150405Z") + ".dump"
	if err := os.WriteFile(filepath.Join(backups, planted), []byte("a backup"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := gramdavtest.Start(t, withBackups(t, backups), withBackupInterval(time.Hour))

	h := health(t, s)
	if want := "next at " + recent.Add(time.Hour).Format(time.RFC3339); !strings.Contains(h, planted) || !strings.Contains(h, want) {
		t.Errorf("/healthz does not report the backup %s and %q:\n%s", planted, want, h)
	}
	if files := backupFiles(t, backups); len(files) != 1 {
		t.Errorf("backups %v; want no new backup within the interval", files)
	}
}

func TestServeKeepsServingAndReportsBackupFailures(t *testing.T) {
	failing := filepath.Join(t.TempDir(), "pg_dump")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho 'pg_dump: error: simulated failure' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ pgDump, reason string }{
		"pg_dump missing": {filepath.Join(t.TempDir(), "no-pg_dump"), "no-pg_dump"},
		"pg_dump fails":   {failing, "simulated failure"},
	} {
		t.Run(name, func(t *testing.T) {
			s := gramdavtest.Start(t, gramdavtest.WithConfig(func(c *config.Config) {
				c.Backup.Enabled, c.Backup.Dir = true, t.TempDir()
				c.Backup.PgDump = tc.pgDump
			}))
			alice := s.AddCredential(t, "alice", false)

			eventually(t, "/healthz reports the failed backup", func() bool {
				h := health(t, s)
				return strings.Contains(h, "backup: FAILED") && strings.Contains(h, tc.reason)
			})
			expectStatus(t, s.Do(t, "MKCOL", "/dav/files/alice/still-serving", &alice, nil, ""), http.StatusCreated, "MKCOL after a failed backup")
		})
	}
}

func TestHealthSaysBackupsAreOffWhenTheyAreTurnedOff(t *testing.T) {
	s := gramdavtest.Start(t, gramdavtest.WithConfig(func(c *config.Config) {
		c.Backup.Enabled, c.Backup.Dir = false, t.TempDir()
	}))

	if h := health(t, s); !strings.Contains(h, "backup: off") {
		t.Errorf("/healthz does not say backups are off:\n%s", h)
	}
}

func TestServeRefusesToStartWithoutABackupDirectoryUnlessBackupsAreTurnedOff(t *testing.T) {
	s := gramdavtest.Start(t, gramdavtest.WithWorkers("alice"))
	s.Stop(t)

	err := s.OpenSecond(t, func(c *config.Config) { c.Backup.Enabled, c.Backup.Dir = true, "" })

	if err == nil || !strings.Contains(err.Error(), "[backup]") || !strings.Contains(err.Error(), "enabled = false") {
		t.Errorf("serve with backups on and no backup directory: err = %v, want one asking for dir in [backup] or enabled = false", err)
	}
	if err := s.OpenSecond(t, func(c *config.Config) { c.Backup.Enabled, c.Backup.Dir = false, "" }); err != nil {
		t.Errorf("serve with backups turned off: %v", err)
	}
}
