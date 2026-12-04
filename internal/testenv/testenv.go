// Package testenv gives tests the real external programs gramDAV runs
// against: a PostgreSQL server and the rclone binary.
//
// Both come from environment variables, and tests that need them are skipped
// with a clear message when they are unset:
//
//	GRAMDAV_TEST_DATABASE_URL  admin URL of a server where tests may create databases
//	GRAMDAV_TEST_RCLONE        path to the rclone binary
//	GRAMDAV_TEST_PG_BIN        directory with pg_dump and pg_restore, if not on PATH
//
// Many test processes may share one PostgreSQL server at the same time, so
// every call to [Database] creates its own uniquely named database and drops
// it when the test ends. Nothing here uses fixed names, ports or paths.
//
// This package must not import gramDAV's own packages, so that any package's
// internal tests can use it. The in-process gramDAV server lives in
// gramdav/internal/gramdavtest.
package testenv

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Environment variables read by this package.
const (
	DatabaseURLEnv = "GRAMDAV_TEST_DATABASE_URL"
	RcloneEnv      = "GRAMDAV_TEST_RCLONE"
	// PgBinEnv is the directory holding PostgreSQL's client programs
	// (pg_dump, pg_restore) when they are not on PATH. Their major version
	// must not be older than the test server's.
	PgBinEnv = "GRAMDAV_TEST_PG_BIN"
)

// PgTool returns the path of a PostgreSQL client program such as pg_dump,
// from the directory in GRAMDAV_TEST_PG_BIN or else from PATH. It skips the
// test when the program is in neither.
func PgTool(t testing.TB, name string) string {
	t.Helper()
	if dir := os.Getenv(PgBinEnv); dir != "" {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s: %v", PgBinEnv, err)
		}
		return p
	}
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not on PATH and %s is not set; set it to the directory holding PostgreSQL's client programs", name, PgBinEnv)
	}
	return p
}

// Database creates an empty database for this test and returns its
// connection URL. The database is dropped when the test ends.
func Database(t testing.TB) string {
	t.Helper()
	admin := os.Getenv(DatabaseURLEnv)
	if admin == "" {
		t.Skipf("%s is not set; it must point at a PostgreSQL server where tests may create databases", DatabaseURLEnv)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("parse %s: %v", DatabaseURLEnv, err)
	}
	name := "gramdav_test_" + randomHex(t, 8)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("connect to %s: %v", DatabaseURLEnv, err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, admin)
		if err != nil {
			t.Errorf("drop test database %s: %v", name, err)
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop test database %s: %v", name, err)
		}
	})

	u.Path = "/" + name
	return u.String()
}

// Rclone runs the real rclone binary with a private config file.
type Rclone struct {
	bin    string
	dir    string
	config string
}

// NewRclone returns an rclone with an empty config in a temporary directory.
func NewRclone(t testing.TB) *Rclone {
	t.Helper()
	bin := os.Getenv(RcloneEnv)
	if bin == "" {
		t.Skipf("%s is not set; it must be the path to an rclone binary", RcloneEnv)
	}
	dir := t.TempDir()
	r := &Rclone{bin: bin, dir: dir, config: filepath.Join(dir, "rclone.conf")}
	if err := os.WriteFile(r.config, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return r
}

// AddWebDAVRemote adds a remote named name that talks to a gramDAV endpoint
// the way the deployment docs tell admins to configure it.
func (r *Rclone) AddWebDAVRemote(t testing.TB, name, endpoint, user, password string) {
	t.Helper()
	obscured, err := r.Run("obscure", "--", password) // passwords may start with "-"
	if err != nil {
		t.Fatalf("rclone obscure: %v", err)
	}
	section := fmt.Sprintf("[%s]\ntype = webdav\nurl = %s\nvendor = nextcloud\nnextcloud_chunk_size = 64Mi\nuser = %s\npass = %s\n\n",
		name, endpoint, user, strings.TrimSpace(obscured))
	f, err := os.OpenFile(r.config, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(section); err != nil {
		t.Fatal(err)
	}
}

// Run runs rclone with args and returns its standard output. Retries are
// turned down so that a refused request fails quickly. On failure the error
// includes rclone's standard error.
func (r *Rclone) Run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	full := append([]string{"--config", r.config, "--retries", "1", "--low-level-retries", "1"}, args...)
	cmd := exec.CommandContext(ctx, r.bin, full...)
	cmd.Env = append(os.Environ(),
		"RCLONE_CACHE_DIR="+filepath.Join(r.dir, "cache"),
		"RCLONE_TEMP_DIR="+r.dir,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("rclone %s: %w\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

// MustRun is Run that fails the test on error.
func (r *Rclone) MustRun(t testing.TB, args ...string) string {
	t.Helper()
	out, err := r.Run(args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func randomHex(t testing.TB, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
