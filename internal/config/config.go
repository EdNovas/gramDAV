// Package config loads gramDAV's TOML config file.
//
// gramdav.example.toml at the repository root documents every key. Relative
// file paths in the config are resolved against the directory that holds the
// config file, so a config and its master key can travel together.
//
// To add a setting: add a field with a `toml` tag to the right section struct,
// give it a default in [Default] if it has one, validate it in
// [Config.validate], and document it in gramdav.example.toml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pelletier/go-toml/v2"

	// Time zones for daily_cap_timezone, also where the system has none
	// (minimal container images).
	_ "time/tzdata"

	"gramdav/internal/encryption"
)

// Config is the whole config file.
type Config struct {
	// MasterKeyFile is the master key's path, outside the database.
	MasterKeyFile string   `toml:"master_key_file"`
	Database      Database `toml:"database"`
	HTTP          HTTP     `toml:"http"`
	WebDAV        WebDAV   `toml:"webdav"`
	Telegram      Telegram `toml:"telegram"`
	Channels      Channels `toml:"channels"`
	// Retention is what happens to deleted and overwritten content.
	Retention Retention `toml:"retention"`
	// Worker holds the settings every Worker uses unless Workers overrides
	// them for it.
	Worker Worker `toml:"worker"`
	// Workers overrides settings for single Workers, by Worker name.
	Workers    map[string]WorkerOverride `toml:"workers"`
	Encryption Encryption                `toml:"encryption"`
	Backup     Backup                    `toml:"backup"`
	Integrity  Integrity                 `toml:"integrity"`
	Upload     Upload                    `toml:"upload"`
	Read       Read                      `toml:"read"`
}

// Read is the [read] section: how files are read back from Telegram.
type Read struct {
	// ReadAhead is how many 1 MiB blocks a read stream requests at once,
	// ahead of what its client has read.
	ReadAhead int `toml:"read_ahead"`
	// ResendAfter is how long a block request may take before it is sent
	// again on another connection; the first answer wins.
	ResendAfter Duration `toml:"resend_after"`
	// MultiWorker spreads the blocks of each read stream over every Worker
	// that is not flood-waited, instead of one Worker at a time.
	MultiWorker bool `toml:"multi_worker"`
}

// Upload is the [upload] section: uploads, plain PUTs and chunked uploads
// (ADR-0004).
type Upload struct {
	// SpoolDir is where uploads keep the data they received until
	// Telegram has confirmed it: at most two slices per upload in progress.
	// gramDAV creates it, and empties it when it starts.
	SpoolDir string `toml:"spool_dir"`
	// RepeatedMoveWindow is how long after an upload was committed a
	// repeated MOVE of it still succeeds, in case the client did not get
	// the first answer.
	RepeatedMoveWindow Duration `toml:"repeated_move_window"`
	// IdleTimeout cancels an upload in progress that no request has
	// touched for this long, such as one its client gave up on.
	IdleTimeout Duration `toml:"idle_timeout"`
}

// Encryption is the [encryption] section.
type Encryption struct {
	// Enabled makes new content encrypted (ADR-0006). Each file records
	// whether it is, so turning this off leaves encrypted files readable.
	Enabled bool `toml:"enabled"`
}

// Integrity is the [integrity] section: the integrity check.
type Integrity struct {
	// Interval is how often serve checks that every slice message is still
	// in its storage channel.
	Interval Duration `toml:"interval"`
}

// Backup is the [backup] section: metadata backups with pg_dump (ADR-0003).
type Backup struct {
	// Enabled makes serve back up every Interval (the default). With it,
	// serve refuses to start without Dir: losing the database without a
	// backup loses every file. false turns scheduled backups off.
	Enabled bool `toml:"enabled"`
	// Dir is where backups go, on another physical disk than the database.
	// gramDAV never creates it, so that an unmounted backup disk is a
	// failure rather than a silent write to the wrong disk.
	Dir string `toml:"dir"`
	// Interval is how often serve backs up.
	Interval Duration `toml:"interval"`
	// Retention is how long backups are kept; older ones are deleted after
	// each successful backup.
	Retention Duration `toml:"retention"`
	// PgDump is the pg_dump program, a path or a name looked up in PATH.
	// Its major version must not be older than the database server's.
	PgDump string `toml:"pg_dump"`
}

// Telegram is the [telegram] section: the API credentials from
// my.telegram.org that every Worker shares. They are needed to log in and to
// serve with Workers, not for anything else.
type Telegram struct {
	APIID   int    `toml:"api_id"`
	APIHash string `toml:"api_hash"`
}

// Worker is the [worker] section.
type Worker struct {
	// SliceSize is the size of the slices a Worker uploads, counted as
	// uploaded to Telegram (encryption overhead included). A Worker whose
	// Telegram upload limit is smaller uses its limit instead.
	SliceSize Size `toml:"slice_size"`
	// ConcurrentUploads is how many slices a Worker uploads at once.
	ConcurrentUploads int `toml:"concurrent_uploads"`
	// DailyCap is how much a Worker uploads in a day (CONTEXT.md: 每日上限),
	// counted as uploaded to Telegram. It is a soft cap: once every Worker
	// has reached it, new chunked uploads are refused, but uploads in
	// progress and plain PUTs go on.
	DailyCap Size `toml:"daily_cap"`
	// DailyCapTimezone is the time zone (IANA name, such as
	// "Europe/Berlin") whose midnight starts a new day for DailyCap.
	DailyCapTimezone string `toml:"daily_cap_timezone"`
	// ReadStreams is how many read streams (GETs) a Worker serves at once.
	ReadStreams int `toml:"read_streams"`
	// DownloadConnections is how many connections a Worker downloads
	// blocks over; block requests beyond them wait for one.
	DownloadConnections int `toml:"download_connections"`
}

// WorkerOverride is a [workers.NAME] section. Zero values mean "as in
// [worker]".
type WorkerOverride struct {
	SliceSize           Size `toml:"slice_size"`
	ConcurrentUploads   int  `toml:"concurrent_uploads"`
	DailyCap            Size `toml:"daily_cap"`
	ReadStreams         int  `toml:"read_streams"`
	DownloadConnections int  `toml:"download_connections"`
}

// Channels is the [channels] section: storage channels.
type Channels struct {
	// MaxMessages is how many slice messages a storage channel takes
	// before it takes no new files.
	MaxMessages int64 `toml:"max_messages"`
}

// Retention is the [retention] section: what happens to content after its
// file is deleted or overwritten.
type Retention struct {
	// Period is the retention period: how long such content stays in its
	// storage channel, restorable with `gramdav restore`, before it is
	// purged.
	Period Duration `toml:"period"`
}

// SliceSize is the configured slice size of the named Worker.
func (c Config) SliceSize(worker string) Size {
	if o := c.Workers[worker].SliceSize; o > 0 {
		return o
	}
	return c.Worker.SliceSize
}

// ConcurrentUploads is how many slices the named Worker uploads at once.
func (c Config) ConcurrentUploads(worker string) int {
	if o := c.Workers[worker].ConcurrentUploads; o > 0 {
		return o
	}
	return c.Worker.ConcurrentUploads
}

// DailyCap is the named Worker's daily cap.
func (c Config) DailyCap(worker string) Size {
	if o := c.Workers[worker].DailyCap; o > 0 {
		return o
	}
	return c.Worker.DailyCap
}

// DownloadConnections is how many connections the named Worker downloads
// blocks over.
func (c Config) DownloadConnections(worker string) int {
	if o := c.Workers[worker].DownloadConnections; o > 0 {
		return o
	}
	return c.Worker.DownloadConnections
}

// ReadStreams is how many read streams the named Worker serves at once.
func (c Config) ReadStreams(worker string) int {
	if o := c.Workers[worker].ReadStreams; o > 0 {
		return o
	}
	return c.Worker.ReadStreams
}

// DailyCapLocation is the time zone whose midnight starts a new day for
// daily caps.
func (c Config) DailyCapLocation() *time.Location {
	loc, err := time.LoadLocation(c.Worker.DailyCapTimezone)
	if err != nil {
		return time.UTC // validate refuses such a config
	}
	return loc
}

// Database is the [database] section.
type Database struct {
	// URL is a PostgreSQL connection string, URL or key=value form.
	URL string `toml:"url"`
}

// HTTP is the [http] section.
type HTTP struct {
	// Listen is the address the WebDAV and health endpoints listen on.
	// TLS is left to a reverse proxy.
	Listen string `toml:"listen"`
}

// WebDAV is the [webdav] section.
type WebDAV struct {
	// Quota is the total capacity reported to WebDAV clients.
	Quota Size `toml:"quota"`
	// MaxPutSize is the largest file a plain (not chunked) PUT may store;
	// bigger ones get 413. It must not be smaller than rclone's
	// nextcloud_chunk_size, or rclone could not upload files between the
	// two sizes.
	MaxPutSize Size `toml:"max_put_size"`
}

// Default returns the values used for keys a config file leaves out.
func Default() Config {
	return Config{
		HTTP:     HTTP{Listen: "127.0.0.1:8080"},
		WebDAV:   WebDAV{MaxPutSize: 64 << 20},
		Channels: Channels{MaxMessages: 500_000},
		// Spec: one slice at a time, 100 GB a day, a day in UTC; two read
		// streams over 8 download connections.
		Worker: Worker{SliceSize: 1 << 30, ConcurrentUploads: 1, DailyCap: 100e9, DailyCapTimezone: "UTC",
			ReadStreams: 2, DownloadConnections: 8},
		// Spec: deleted and overwritten content is kept for 7 days.
		Retention: Retention{Period: Duration(7 * 24 * time.Hour)},

		Encryption: Encryption{Enabled: true},
		Backup: Backup{
			Enabled:   true,
			Interval:  Duration(6 * time.Hour),
			Retention: Duration(14 * 24 * time.Hour),
			PgDump:    "pg_dump",
		},
		// Spec: check every slice message once a month.
		Integrity: Integrity{Interval: Duration(30 * 24 * time.Hour)},
		Upload: Upload{
			SpoolDir: "/var/lib/gramdav/spool",
			// Spec: a repeated MOVE succeeds for an hour after the commit.
			RepeatedMoveWindow: Duration(time.Hour),
			IdleTimeout:        Duration(24 * time.Hour),
		},
		// Spec: 8 blocks ahead; a block request is sent again after 3
		// seconds.
		Read: Read{ReadAhead: 8, ResendAfter: Duration(3 * time.Second)},
	}
}

// Load reads and validates the config file at path.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	cfg := Default()
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			return Config{}, fmt.Errorf("config %s: unknown keys:\n%s", path, strict.String())
		}
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if !filepath.IsAbs(cfg.MasterKeyFile) {
		cfg.MasterKeyFile = filepath.Join(filepath.Dir(path), cfg.MasterKeyFile)
	}
	if !filepath.IsAbs(cfg.Upload.SpoolDir) {
		cfg.Upload.SpoolDir = filepath.Join(filepath.Dir(path), cfg.Upload.SpoolDir)
	}
	if cfg.Backup.Dir != "" && !filepath.IsAbs(cfg.Backup.Dir) {
		cfg.Backup.Dir = filepath.Join(filepath.Dir(path), cfg.Backup.Dir)
	}
	return cfg, nil
}

// Write writes cfg to path as TOML, creating or replacing the file with
// permissions 0600. Tests use it to produce config files.
func Write(path string, cfg Config) error {
	data, err := toml.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func (c Config) validate() error {
	var errs []error
	if c.MasterKeyFile == "" {
		errs = append(errs, errors.New("master_key_file is required"))
	}
	if c.Database.URL == "" {
		errs = append(errs, errors.New("database.url is required"))
	}
	if c.HTTP.Listen == "" {
		errs = append(errs, errors.New("http.listen must not be empty"))
	}
	if c.WebDAV.Quota <= 0 {
		errs = append(errs, errors.New("webdav.quota is required and must be positive"))
	}
	if c.WebDAV.MaxPutSize <= 0 {
		errs = append(errs, errors.New("webdav.max_put_size must be positive"))
	}
	if c.Channels.MaxMessages <= 0 {
		errs = append(errs, errors.New("channels.max_messages must be positive"))
	}
	if c.Retention.Period <= 0 {
		errs = append(errs, errors.New("retention.period must be positive"))
	}
	if c.Telegram.APIID < 0 {
		errs = append(errs, errors.New("telegram.api_id must not be negative"))
	}
	if c.Worker.SliceSize <= 0 {
		errs = append(errs, errors.New("worker.slice_size must be positive"))
	}
	if c.Backup.Interval <= 0 {
		errs = append(errs, errors.New("backup.interval must be positive"))
	}
	if c.Backup.Retention <= 0 {
		errs = append(errs, errors.New("backup.retention must be positive"))
	}
	if c.Backup.PgDump == "" {
		errs = append(errs, errors.New("backup.pg_dump must not be empty"))
	}
	if c.Worker.ConcurrentUploads <= 0 {
		errs = append(errs, errors.New("worker.concurrent_uploads must be positive"))
	}
	if c.Worker.DailyCap <= 0 {
		errs = append(errs, errors.New("worker.daily_cap must be positive"))
	}
	if _, err := time.LoadLocation(c.Worker.DailyCapTimezone); err != nil || c.Worker.DailyCapTimezone == "" {
		errs = append(errs, fmt.Errorf("worker.daily_cap_timezone %q is not a time zone such as \"UTC\" or \"Europe/Berlin\"", c.Worker.DailyCapTimezone))
	}
	if c.Worker.ReadStreams <= 0 {
		errs = append(errs, errors.New("worker.read_streams must be positive"))
	}
	if c.Worker.DownloadConnections <= 0 {
		errs = append(errs, errors.New("worker.download_connections must be positive"))
	}
	if c.Read.ReadAhead <= 0 {
		errs = append(errs, errors.New("read.read_ahead must be positive"))
	}
	if c.Read.ResendAfter <= 0 {
		errs = append(errs, errors.New("read.resend_after must be positive"))
	}
	for name, o := range c.Workers {
		if o.ReadStreams < 0 {
			errs = append(errs, fmt.Errorf("workers.%s.read_streams must not be negative", name))
		}
		if o.DownloadConnections < 0 {
			errs = append(errs, fmt.Errorf("workers.%s.download_connections must not be negative", name))
		}
		if o.SliceSize < 0 {
			errs = append(errs, fmt.Errorf("workers.%s.slice_size must not be negative", name))
		}
		if o.ConcurrentUploads < 0 {
			errs = append(errs, fmt.Errorf("workers.%s.concurrent_uploads must not be negative", name))
		}
		if o.DailyCap < 0 {
			errs = append(errs, fmt.Errorf("workers.%s.daily_cap must not be negative", name))
		}
	}
	if c.Upload.SpoolDir == "" {
		errs = append(errs, errors.New("upload.spool_dir must not be empty"))
	}
	if c.Upload.RepeatedMoveWindow <= 0 {
		errs = append(errs, errors.New("upload.repeated_move_window must be positive"))
	}
	if c.Upload.IdleTimeout <= 0 {
		errs = append(errs, errors.New("upload.idle_timeout must be positive"))
	}
	if c.Integrity.Interval <= 0 {
		errs = append(errs, errors.New("integrity.interval must be positive"))
	}
	errs = append(errs, c.checkEncryptedSlices()...)
	return errors.Join(errs...)
}

// checkEncryptedSlices reports slice sizes too small for one encrypted
// segment, when encryption is on.
func (c Config) checkEncryptedSlices() []error {
	if !c.Encryption.Enabled {
		return nil
	}
	var errs []error
	tooSmall := func(key string, s Size) {
		if s > 0 && s < encryption.StoredSegmentSize {
			errs = append(errs, fmt.Errorf("%s must be at least %d bytes with encryption on: an encrypted slice holds whole %d-byte segments",
				key, encryption.StoredSegmentSize, encryption.StoredSegmentSize))
		}
	}
	tooSmall("worker.slice_size", c.Worker.SliceSize)
	for name, o := range c.Workers {
		tooSmall("workers."+name+".slice_size", o.SliceSize)
	}
	return errs
}
