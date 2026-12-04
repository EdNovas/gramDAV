package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gramdav/internal/cli"
	"gramdav/internal/testenv"
)

// writeConfig writes a minimal config file in the format documented in
// gramdav.example.toml and returns its path.
func writeConfig(t *testing.T, dbURL string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "gramdav.toml")
	text := `master_key_file = "keys/master.key"

[database]
url = "` + dbURL + `"

[http]
listen = "127.0.0.1:0"

[webdav]
quota = "1 TiB"
`
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := cli.Run(context.Background(), args, &stdout, &stderr)
	t.Logf("gramdav %s\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), stdout.String(), stderr.String())
	return stdout.String(), err
}

func TestInitCreatesPrivateMasterKeyAndMigratesDatabase(t *testing.T) {
	cfg := writeConfig(t, testenv.Database(t))

	if _, err := run(t, "init", "-config", cfg); err != nil {
		t.Fatalf("init: %v", err)
	}

	keyPath := filepath.Join(filepath.Dir(cfg), "keys", "master.key")
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("master key file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("master key file permissions = %o, want 600", perm)
	}
	// The database schema exists: managing access credentials works.
	if _, err := run(t, "credential", "add", "-config", cfg, "alice"); err != nil {
		t.Errorf("credential add after init: %v", err)
	}
}

func TestInitRefusesToOverwriteExistingMasterKey(t *testing.T) {
	cfg := writeConfig(t, testenv.Database(t))
	if _, err := run(t, "init", "-config", cfg); err != nil {
		t.Fatalf("first init: %v", err)
	}
	keyPath := filepath.Join(filepath.Dir(cfg), "keys", "master.key")
	before, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}

	_, err = run(t, "init", "-config", cfg)
	if err == nil {
		t.Fatal("second init succeeded, want an error about the existing master key")
	}
	if !strings.Contains(err.Error(), "master key") {
		t.Errorf("second init error = %q, want it to mention the master key", err)
	}
	after, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("second init changed the master key file")
	}
}

func TestCredentialsCanBeAddedListedAndRemoved(t *testing.T) {
	cfg := writeConfig(t, testenv.Database(t))
	if _, err := run(t, "init", "-config", cfg); err != nil {
		t.Fatal(err)
	}

	alicePassword, err := run(t, "credential", "add", "-config", cfg, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "-config", cfg, "credential", "add", "-read-only", "viewer"); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(alicePassword) == "" {
		t.Error("credential add printed no password")
	}
	if _, err := run(t, "credential", "add", "-config", cfg, "alice"); err == nil {
		t.Error("adding a second credential named alice succeeded")
	}

	list, err := run(t, "credential", "list", "-config", cfg)
	if err != nil {
		t.Fatal(err)
	}
	assertListed(t, list, "alice", "read-write")
	assertListed(t, list, "viewer", "read-only")
	if strings.Contains(list, strings.TrimSpace(alicePassword)) {
		t.Error("credential list shows a password")
	}

	if _, err := run(t, "credential", "remove", "-config", cfg, "viewer"); err != nil {
		t.Fatal(err)
	}
	list, err = run(t, "credential", "list", "-config", cfg)
	if err != nil {
		t.Fatal(err)
	}
	assertListed(t, list, "alice", "read-write")
	if strings.Contains(list, "viewer") {
		t.Errorf("removed credential still listed:\n%s", list)
	}
	if _, err := run(t, "credential", "remove", "-config", cfg, "viewer"); err == nil {
		t.Error("removing a missing credential succeeded")
	}
}

func assertListed(t *testing.T, list, name, access string) {
	t.Helper()
	for _, line := range strings.Split(list, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == name {
			if f[1] != access {
				t.Errorf("%s is listed as %s, want %s", name, f[1], access)
			}
			return
		}
	}
	t.Errorf("%s is not listed:\n%s", name, list)
}

func TestServeRefusesToStartWithoutMasterKey(t *testing.T) {
	cfg := writeConfig(t, testenv.Database(t))

	_, err := run(t, "serve", "-config", cfg)
	if err == nil {
		t.Fatal("serve without a master key file succeeded")
	}
	if !strings.Contains(err.Error(), "master key") {
		t.Errorf("serve error = %q, want it to mention the master key", err)
	}
}
