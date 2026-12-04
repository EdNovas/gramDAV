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
	if !cfg.Backup.Enabled || cfg.Backup.Dir == "" || cfg.Backup.Retention != config.Duration(14*24*time.Hour) {
		t.Errorf("backup = %+v, want backups on, the example's directory and 14-day retention", cfg.Backup)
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

func TestConcurrentUploadsAndDailyCapDefaultToSpecAndCanBeSetPerWorker(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if n, c := cfg.ConcurrentUploads("alice"), cfg.DailyCap("alice"); n != 1 || c != 100e9 {
		t.Errorf("without config: %d concurrent uploads, daily cap %v; want 1 and 100 GB", n, c)
	}
	if loc := cfg.DailyCapLocation(); loc.String() != "UTC" {
		t.Errorf("without config the daily cap resets at midnight %s, want UTC", loc)
	}
	cfg, err = load(t, base+"[webdav]\nquota = \"1 TiB\"\n"+
		"[worker]\nconcurrent_uploads = 2\ndaily_cap = \"50 GB\"\ndaily_cap_timezone = \"Asia/Shanghai\"\n"+
		"[workers.bob]\nconcurrent_uploads = 3\ndaily_cap = \"1 TB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if n, c := cfg.ConcurrentUploads("alice"), cfg.DailyCap("alice"); n != 2 || c != 50e9 {
		t.Errorf("alice: %d concurrent uploads, daily cap %v; want 2 and 50 GB", n, c)
	}
	if n, c := cfg.ConcurrentUploads("bob"), cfg.DailyCap("bob"); n != 3 || c != 1e12 {
		t.Errorf("bob: %d concurrent uploads, daily cap %v; want 3 and 1 TB", n, c)
	}
	if loc := cfg.DailyCapLocation(); loc.String() != "Asia/Shanghai" {
		t.Errorf("daily cap time zone %s, want Asia/Shanghai", loc)
	}
	for _, bad := range []string{
		"[worker]\nconcurrent_uploads = 0\n", "[worker]\ndaily_cap = \"0\"\n", "[worker]\ndaily_cap_timezone = \"Mars/Olympus\"\n",
		"[worker]\ndaily_cap_timezone = \"\"\n", "[workers.bob]\nconcurrent_uploads = -1\n",
	} {
		if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n"+bad); err == nil {
			t.Errorf("config %q was accepted", bad)
		}
	}
	example, err := config.Load("../../gramdav.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if def := config.Default().Worker; example.Worker != def {
		t.Errorf("the example config sets [worker] %+v, want the defaults %+v", example.Worker, def)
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

func TestRetentionPeriodDefaultsToSevenDaysAndCanBeSet(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := time.Duration(cfg.Retention.Period); got != 7*24*time.Hour {
		t.Errorf("retention period without config = %v, want 7 days", got)
	}
	cfg, err = load(t, base+"[webdav]\nquota = \"1 TiB\"\n[retention]\nperiod = \"30d\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := time.Duration(cfg.Retention.Period); got != 30*24*time.Hour {
		t.Errorf("retention period 30d is %v, want 30 days", got)
	}
	for _, bad := range []string{`"0s"`, `"-1d"`, `"a week"`} {
		if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n[retention]\nperiod = "+bad+"\n"); err == nil {
			t.Errorf("retention period = %s was accepted", bad)
		}
	}
	example, err := config.Load("../../gramdav.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got := time.Duration(example.Retention.Period); got != 7*24*time.Hour {
		t.Errorf("the example config sets a retention period of %v, want the default 7 days", got)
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

func TestBackupsDefaultToEverySixHoursKeptFourteenDays(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	b := cfg.Backup
	if !b.Enabled || time.Duration(b.Interval) != 6*time.Hour || time.Duration(b.Retention) != 14*24*time.Hour || b.PgDump != "pg_dump" || b.Dir != "" {
		t.Errorf("backup defaults %+v; want on, every 6h, kept 14 days, pg_dump from PATH, no directory", b)
	}

	cfg, err = load(t, base+"[webdav]\nquota = \"1 TiB\"\n[backup]\ndir = \"backups\"\ninterval = \"90m\"\nretention = \"1d12h\"\npg_dump = \"/usr/lib/postgresql/17/bin/pg_dump\"\n")
	if err != nil {
		t.Fatal(err)
	}
	b = cfg.Backup
	if time.Duration(b.Interval) != 90*time.Minute || time.Duration(b.Retention) != 36*time.Hour || b.PgDump != "/usr/lib/postgresql/17/bin/pg_dump" {
		t.Errorf("backup %+v; want every 90m, kept 36h, the given pg_dump", b)
	}
	if !filepath.IsAbs(b.Dir) || filepath.Base(b.Dir) != "backups" {
		t.Errorf("backup dir = %q, want an absolute path resolved against the config directory", b.Dir)
	}

	cfg, err = load(t, base+"[webdav]\nquota = \"1 TiB\"\n[backup]\nenabled = false\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Backup.Enabled {
		t.Error("[backup] enabled = false left backups on")
	}

	for _, bad := range []string{`interval = "0s"`, `retention = "-1d"`, `retention = "two weeks"`, `interval = "6"`, `pg_dump = ""`} {
		if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n[backup]\n"+bad+"\n"); err == nil {
			t.Errorf("[backup] %s was accepted", bad)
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
	if got := time.Duration(cfg.Integrity.Interval); got != 30*24*time.Hour {
		t.Errorf("integrity interval without config = %v, want 30 days", got)
	}
	example, err := config.Load("../../gramdav.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got := time.Duration(example.Integrity.Interval); got != 30*24*time.Hour {
		t.Errorf("example integrity interval = %v, want 30 days", got)
	}
	for in, want := range map[string]time.Duration{
		`"7d"`:    7 * 24 * time.Hour,
		`"1d12h"`: 36 * time.Hour,
		`"12h"`:   12 * time.Hour,
	} {
		cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n[integrity]\ninterval = "+in+"\n")
		if err != nil {
			t.Errorf("interval = %s: %v", in, err)
			continue
		}
		if got := time.Duration(cfg.Integrity.Interval); got != want {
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

func TestUploadSettingsHaveDefaultsAndARelativeSpoolDirIsResolved(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upload.SpoolDir != "/var/lib/gramdav/spool" {
		t.Errorf("spool_dir without config = %q, want /var/lib/gramdav/spool", cfg.Upload.SpoolDir)
	}
	if w, i := time.Duration(cfg.Upload.RepeatedMoveWindow), time.Duration(cfg.Upload.IdleTimeout); w != time.Hour || i != 24*time.Hour {
		t.Errorf("repeated_move_window %v, idle_timeout %v without config; want 1h and 24h", w, i)
	}

	cfg, err = load(t, base+"[webdav]\nquota = \"1 TiB\"\n[upload]\nspool_dir = \"spool\"\nrepeated_move_window = \"90m\"\nidle_timeout = \"2d\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cfg.Upload.SpoolDir) || filepath.Base(cfg.Upload.SpoolDir) != "spool" {
		t.Errorf("spool_dir = %q, want an absolute path ending in spool", cfg.Upload.SpoolDir)
	}
	if w, i := time.Duration(cfg.Upload.RepeatedMoveWindow), time.Duration(cfg.Upload.IdleTimeout); w != 90*time.Minute || i != 48*time.Hour {
		t.Errorf("repeated_move_window %v, idle_timeout %v; want 90m and 48h", w, i)
	}
	for _, bad := range []string{`spool_dir = ""`, `repeated_move_window = "0s"`, `idle_timeout = "0s"`} {
		if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n[upload]\n"+bad+"\n"); err == nil {
			t.Errorf("[upload] %s was accepted", bad)
		}
	}
	example, err := config.Load("../../gramdav.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if example.Upload != config.Default().Upload {
		t.Errorf("the example config sets [upload] %+v, want the defaults %+v", example.Upload, config.Default().Upload)
	}
}

func TestReadSettingsDefaultToSpecAndCanBeSetPerWorker(t *testing.T) {
	cfg, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if s, c := cfg.ReadStreams("alice"), cfg.DownloadConnections("alice"); s != 2 || c != 8 {
		t.Errorf("without config: %d read streams over %d download connections; want 2 over 8", s, c)
	}
	if r := cfg.Read; r.ReadAhead != 8 || time.Duration(r.ResendAfter) != 3*time.Second || r.MultiWorker {
		t.Errorf("[read] without config = %+v; want 8 blocks ahead, resend after 3s, multi-Worker reads off", r)
	}

	cfg, err = load(t, base+"[webdav]\nquota = \"1 TiB\"\n"+
		"[worker]\nread_streams = 3\ndownload_connections = 16\n"+
		"[workers.bob]\nread_streams = 1\ndownload_connections = 4\n"+
		"[read]\nread_ahead = 16\nresend_after = \"1500ms\"\nmulti_worker = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if s, c := cfg.ReadStreams("alice"), cfg.DownloadConnections("alice"); s != 3 || c != 16 {
		t.Errorf("alice: %d read streams over %d download connections; want 3 over 16", s, c)
	}
	if s, c := cfg.ReadStreams("bob"), cfg.DownloadConnections("bob"); s != 1 || c != 4 {
		t.Errorf("bob: %d read streams over %d download connections; want 1 over 4", s, c)
	}
	if r := cfg.Read; r.ReadAhead != 16 || time.Duration(r.ResendAfter) != 1500*time.Millisecond || !r.MultiWorker {
		t.Errorf("[read] = %+v; want 16 blocks ahead, resend after 1.5s, multi-Worker reads on", r)
	}
	for _, bad := range []string{
		"[worker]\nread_streams = 0\n", "[worker]\ndownload_connections = 0\n",
		"[workers.bob]\nread_streams = -1\n", "[workers.bob]\ndownload_connections = -1\n",
		"[read]\nread_ahead = 0\n", "[read]\nresend_after = \"0s\"\n",
	} {
		if _, err := load(t, base+"[webdav]\nquota = \"1 TiB\"\n"+bad); err == nil {
			t.Errorf("config %q was accepted", bad)
		}
	}
	example, err := config.Load("../../gramdav.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if example.Read != config.Default().Read {
		t.Errorf("the example config sets [read] %+v, want the defaults %+v", example.Read, config.Default().Read)
	}
}
