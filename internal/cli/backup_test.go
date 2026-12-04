package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gramdav/internal/config"
)

// The database password must not appear in pg_dump's command line, which
// every local user can read in the process list: it goes in PGPASSWORD.
func TestBackupPassesTheDatabasePasswordToPgDumpInItsEnvironment(t *testing.T) {
	t.Setenv("PGPASSWORD", "")
	// This pg_dump writes its arguments and PGPASSWORD into the backup.
	pgDump := filepath.Join(t.TempDir(), "pg_dump")
	script := "#!/bin/sh\nprintf 'args: %s\\n' \"$*\"\nprintf 'PGPASSWORD: %s\\n' \"$PGPASSWORD\"\n"
	if err := os.WriteFile(pgDump, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ url, password, conn string }{
		"URL": {
			"postgres://gramdav:s3cret%20pw@db.example:5433/gramdav?sslmode=disable",
			"s3cret pw", "postgres://gramdav@db.example:5433/gramdav?sslmode=disable",
		},
		"URL with password parameter": {
			"postgres://gramdav@db.example/gramdav?password=s3cret&sslmode=disable",
			"s3cret", "postgres://gramdav@db.example/gramdav?sslmode=disable",
		},
		"key=value": {
			`host=db.example user=gramdav password='it\'s secret' dbname=gramdav`,
			"it's secret", "host=db.example user=gramdav dbname=gramdav",
		},
		"key=value unquoted": {
			`host=db.example password = s3cret dbname=gramdav`,
			"s3cret", "host=db.example dbname=gramdav",
		},
		"no password": {
			"postgres://gramdav@db.example/gramdav", "", "postgres://gramdav@db.example/gramdav",
		},
	} {
		t.Run(name, func(t *testing.T) {
			backups := t.TempDir()
			cfg := config.Default()
			cfg.MasterKeyFile = "master.key"
			cfg.Database.URL = tc.url
			cfg.WebDAV.Quota = 1 << 40
			cfg.Backup.Dir, cfg.Backup.PgDump = backups, pgDump
			path := filepath.Join(t.TempDir(), "gramdav.toml")
			if err := config.Write(path, cfg); err != nil {
				t.Fatal(err)
			}

			if _, err := run(t, "backup", "-config", path); err != nil {
				t.Fatalf("gramdav backup: %v", err)
			}

			entries, err := os.ReadDir(backups)
			if err != nil || len(entries) != 1 {
				t.Fatalf("backup directory holds %v (%v), want one backup", entries, err)
			}
			got, err := os.ReadFile(filepath.Join(backups, entries[0].Name()))
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(got), "\n")
			if tc.password != "" && strings.Contains(lines[0], tc.password) {
				t.Errorf("the password is on pg_dump's command line: %s", lines[0])
			}
			if !strings.Contains(lines[0], "--dbname="+tc.conn) {
				t.Errorf("pg_dump %s; want --dbname=%s", lines[0], tc.conn)
			}
			if want := "PGPASSWORD: " + tc.password; lines[1] != want {
				t.Errorf("pg_dump's environment has %q, want %q", lines[1], want)
			}
		})
	}
}
