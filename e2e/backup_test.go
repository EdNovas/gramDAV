package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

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
