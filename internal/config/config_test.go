package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func TestMissingAndUnknownKeysAreRejected(t *testing.T) {
	if _, err := load(t, base); err == nil || !strings.Contains(err.Error(), "webdav.quota") {
		t.Errorf("config without a quota: err = %v, want one naming webdav.quota", err)
	}
	if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\nquotta = 1\n"); err == nil || !strings.Contains(err.Error(), "quotta") {
		t.Errorf("config with a misspelled key: err = %v, want one naming it", err)
	}
}
