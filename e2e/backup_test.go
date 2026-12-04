package e2e

import (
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
		c.Backup.Dir = dir
		c.Backup.PgDump = pgDump
	})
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
	s, alice, rc := startWithStorage(t, withBackups(t, backups), withSliceSize(testSliceSize))
	local := writeLocal(t, map[string][]byte{
		"media/film.mkv":     randomBytes(1, 3*testSliceSize+12345),
		"media/empty.txt":    nil,
		"docs/a/b/notes.txt": []byte("written before the backup\n"),
	})
	rc.MustRun(t, "copy", local, "alice:")

	if _, err := s.CLI(t, "backup"); err != nil {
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
	s := gramdavtest.Start(t, withBackups(t, backups))
	if _, err := s.CLI(t, "backup"); err != nil {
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

	out, err := s.CLI(t, "backup")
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
	s := gramdavtest.Start(t, withBackups(t, backups))
	if _, err := s.CLI(t, "backup"); err != nil {
		t.Fatalf("gramdav backup: %v", err)
	}
	old := plantBackup(t, backups, filepath.Join(backups, backupFiles(t, backups)[0]), time.Now().Add(-30*24*time.Hour))
	broken := s.Config
	broken.Backup.PgDump = filepath.Join(t.TempDir(), "no-pg_dump")
	brokenConfig := filepath.Join(t.TempDir(), "gramdav.toml")
	if err := config.Write(brokenConfig, broken); err != nil {
		t.Fatal(err)
	}

	if _, err := s.CLI(t, "-config", brokenConfig, "backup"); err == nil {
		t.Fatal("gramdav backup with a missing pg_dump succeeded")
	}

	if files := backupFiles(t, backups); !slices.Contains(files, old) || len(files) != 2 {
		t.Errorf("after a failed backup the directory holds %v, want the 2 earlier backups", files)
	}
	if entries, _ := os.ReadDir(backups); len(entries) != 2 {
		t.Errorf("a failed backup left files behind: %v", entries)
	}
}
