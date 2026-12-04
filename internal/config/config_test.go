package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gramdav/internal/config"
)

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := config.Load("../../gramdav.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WebDAV.Quota != 10<<40 {
		t.Errorf("quota = %d, want 10 TiB", cfg.WebDAV.Quota)
	}
	if cfg.MasterKeyFile != "/var/lib/gramdav/master.key" || cfg.HTTP.Listen != "127.0.0.1:8080" {
		t.Errorf("unexpected config %+v", cfg)
	}
	if cfg.Telegram.APIID != 12345 || cfg.Telegram.APIHash == "" {
		t.Errorf("telegram = %+v, want the example credentials", cfg.Telegram)
	}
	if got := cfg.SliceSize("some-worker"); got != 1<<30 {
		t.Errorf("default slice size = %v, want 1 GiB", got)
	}
	if got := cfg.SliceSize("premium-worker"); got != 3000<<20 {
		t.Errorf("premium-worker slice size = %v, want 3000 MiB", got)
	}
}

func TestSliceSizeDefaultsToOneGiBAndCanBeSetPerWorker(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.SliceSize("alice"); got != 1<<30 {
		t.Errorf("slice size without config = %v, want 1 GiB", got)
	}
	cfg, err = load(t, base+"[webdav]\nquota = \"1 TiB\"\n[worker]\nslice_size = \"512 MiB\"\n[workers.bob]\nslice_size = \"2 GiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if a, b := cfg.SliceSize("alice"), cfg.SliceSize("bob"); a != 512<<20 || b != 2<<30 {
		t.Errorf("slice sizes alice %v, bob %v; want 512 MiB and 2 GiB", a, b)
	}
	if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n[worker]\nslice_size = \"0\"\n"); err == nil {
		t.Error("slice_size = 0 was accepted")
	}
}

func TestPlainPutLimitAndChannelMessageCapDefaultAndCanBeSet(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WebDAV.MaxPutSize != 64<<20 || cfg.Channels.MaxMessages != 500000 {
		t.Errorf("max_put_size %v, max_messages %d; want 64 MiB and 500000 by default", cfg.WebDAV.MaxPutSize, cfg.Channels.MaxMessages)
	}
	cfg, err = load(t, base+"[webdav]\nquota = \"1 TiB\"\nmax_put_size = \"128 MiB\"\n[channels]\nmax_messages = 1000\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WebDAV.MaxPutSize != 128<<20 || cfg.Channels.MaxMessages != 1000 {
		t.Errorf("max_put_size %v, max_messages %d; want 128 MiB and 1000", cfg.WebDAV.MaxPutSize, cfg.Channels.MaxMessages)
	}
	if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n[channels]\nmax_messages = 0\n"); err == nil {
		t.Error("max_messages = 0 was accepted")
	}
}

func TestEncryptionIsOnUnlessTurnedOff(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Encryption.Enabled {
		t.Error("encryption is off without config")
	}
	cfg, err = load(t, base+"[webdav]\nquota = \"1 TiB\"\n[encryption]\nenabled = false\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Encryption.Enabled {
		t.Error("encryption.enabled = false left encryption on")
	}
}

func TestEncryptedSlicesMustHoldAtLeastOneSegment(t *testing.T) {
	// One 64 KiB segment is stored as 65552 bytes.
	for _, tc := range []struct {
		config string
		ok     bool
	}{
		{"[worker]\nslice_size = 65552\n", true},
		{"[worker]\nslice_size = 65551\n", false},
		{"[workers.bob]\nslice_size = 65551\n", false},
		{"[encryption]\nenabled = false\n[worker]\nslice_size = 65551\n", true},
	} {
		_, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n"+tc.config)
		if (err == nil) != tc.ok {
			t.Errorf("config %q: err = %v, want ok = %v", tc.config, err, tc.ok)
		}
	}
}

func load(t *testing.T, text string) (config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gramdav.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Load(path)
}

const base = `master_key_file = "keys/master.key"
[database]
url = "postgres://localhost/gramdav"
`

func TestQuotaSizes(t *testing.T) {
	for in, want := range map[string]config.Size{
		`"10 TiB"`:      10 << 40,
		`"1.5GiB"`:      3 << 29,
		`"100 GB"`:      100e9,
		`"512"`:         512,
		`1099511627776`: 1 << 40,
	} {
		cfg, err := load(t, base+"[webdav]\nquota = "+in+"\n")
		if err != nil {
			t.Errorf("quota = %s: %v", in, err)
			continue
		}
		if cfg.WebDAV.Quota != want {
			t.Errorf("quota = %s parsed as %d, want %d", in, cfg.WebDAV.Quota, want)
		}
	}
	for _, in := range []string{`"10 TB/s"`, `"lots"`, `"-1 GiB"`} {
		if _, err := load(t, base+"[webdav]\nquota = "+in+"\n"); err == nil {
			t.Errorf("quota = %s was accepted", in)
		}
	}
}

func TestRelativeMasterKeyPathIsResolvedAgainstConfigDirectory(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cfg.MasterKeyFile) || !strings.HasSuffix(cfg.MasterKeyFile, filepath.Join("keys", "master.key")) {
		t.Errorf("master key path = %q, want an absolute path ending in keys/master.key", cfg.MasterKeyFile)
	}
}

func TestIntegrityCheckIntervalDefaultsToThirtyDaysAndTakesDurations(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Integrity.Interval.Duration(); got != 30*24*time.Hour {
		t.Errorf("integrity interval without config = %v, want 30 days", got)
	}
	example, err := config.Load("../../gramdav.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got := example.Integrity.Interval.Duration(); got != 30*24*time.Hour {
		t.Errorf("example integrity interval = %v, want 30 days", got)
	}
	for in, want := range map[string]time.Duration{
		`"7d"`:    7 * 24 * time.Hour,
		`"1.5d"`:  36 * time.Hour,
		`"12h"`:   12 * time.Hour,
		`"1h30m"`: 90 * time.Minute,
	} {
		cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n[integrity]\ninterval = "+in+"\n")
		if err != nil {
			t.Errorf("interval = %s: %v", in, err)
			continue
		}
		if got := cfg.Integrity.Interval.Duration(); got != want {
			t.Errorf("interval = %s parsed as %v, want %v", in, got, want)
		}
	}
	for _, in := range []string{`"0"`, `"0d"`, `"-1h"`, `"monthly"`, `"30"`} {
		if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n[integrity]\ninterval = "+in+"\n"); err == nil {
			t.Errorf("interval = %s was accepted", in)
		}
	}
}

func TestMissingAndUnknownKeysAreRejected(t *testing.T) {
	if _, err := load(t, base); err == nil || !strings.Contains(err.Error(), "webdav.quota") {
		t.Errorf("config without a quota: err = %v, want one naming webdav.quota", err)
	}
	if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\nquotta = 1\n"); err == nil || !strings.Contains(err.Error(), "quotta") {
		t.Errorf("config with a misspelled key: err = %v, want one naming it", err)
	}
}
