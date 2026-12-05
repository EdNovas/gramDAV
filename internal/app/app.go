// Package app wires gramDAV together: it is the composition root shared by
// the gramdav command and the in-process test server, so that tests run
// exactly what `gramdav serve` runs.
//
// Later tickets add their long-running parts (Workers, retention, backups,
// integrity checks) to [Open] and [Server.Close], and anything tests need to
// control (clocks, the Telegram fake, shortened time constants) to [Options].
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/backup"
	"gramdav/internal/config"
	"gramdav/internal/content"
	"gramdav/internal/credential"
	"gramdav/internal/db"
	"gramdav/internal/integrity"
	"gramdav/internal/masterkey"
	"gramdav/internal/metrics"
	"gramdav/internal/retention"
	"gramdav/internal/schedule"
	"gramdav/internal/telegram"
	"gramdav/internal/telegram/gotd"
	"gramdav/internal/tree"
	"gramdav/internal/webdav"
	"gramdav/internal/worker"
)

// Options carries dependencies that tests replace. The zero value is what
// `gramdav serve` uses.
type Options struct {
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// QueryTracer observes every database statement; see db.Options.
	QueryTracer pgx.QueryTracer
	// Telegram replaces real Telegram; tests set the in-memory fake.
	Telegram telegram.Network
	// WorkerRefresh is how often serve re-reads Worker limits from Telegram
	// and picks up Workers logged in or disabled meanwhile; default
	// DefaultWorkerRefresh.
	WorkerRefresh time.Duration
	// ClientWait is how long a WebDAV request waits for Telegram before
	// gramDAV answers 503; default content.DefaultWait (4 minutes, below
	// rclone's 5-minute wait for response headers).
	ClientWait time.Duration
	// Now is the clock, default time.Now. Tests move it forward.
	Now func() time.Time
	// PurgeInterval is how often serve purges content whose retention
	// period is over; default DefaultPurgeInterval.
	PurgeInterval time.Duration
	// SendGrace is how long shutting down lets a slice whose bytes are all
	// sent be posted and recorded; default content.DefaultSendGrace.
	SendGrace time.Duration
	// MaxInPlaceWait is the longest flood wait an upload waits out with the
	// same Worker; on a longer one it switches Workers. Default
	// schedule.DefaultMaxInPlaceWait.
	MaxInPlaceWait time.Duration
	// Middleware, if set, wraps the HTTP handler. Tests inject faults
	// between client and server with it.
	Middleware func(http.Handler) http.Handler
	// WriteSpool writes to the spool's files; default (*os.File).WriteAt.
	// Tests make the spool's disk full with it.
	WriteSpool func(f *os.File, b []byte, off int64) (int, error)
}

// DefaultWorkerRefresh is the default of Options.WorkerRefresh.
const DefaultWorkerRefresh = 10 * time.Minute

// DefaultPurgeInterval is the default of Options.PurgeInterval.
const DefaultPurgeInterval = time.Hour

func (o Options) logger() *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.Default()
}

// Network returns o.Telegram, or else real Telegram with the API credentials
// in cfg.
func (o Options) Network(cfg config.Config) telegram.Network {
	if o.Telegram != nil {
		return o.Telegram
	}
	return gotd.New(cfg.Telegram.APIID, cfg.Telegram.APIHash, o.logger())
}

// Init creates the master key file and migrates the database. It refuses to
// run when the master key file already exists.
func Init(ctx context.Context, cfg config.Config) ([]string, error) {
	if err := masterkey.Generate(cfg.MasterKeyFile); err != nil {
		if errors.Is(err, masterkey.ErrExists) {
			return nil, fmt.Errorf("%w (to apply database migrations on an existing installation, run `gramdav migrate`)", err)
		}
		return nil, err
	}
	return Migrate(ctx, cfg)
}

// Migrate applies pending database migrations.
func Migrate(ctx context.Context, cfg config.Config) ([]string, error) {
	pool, err := db.Connect(ctx, cfg.Database.URL, db.Options{})
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	return db.Migrate(ctx, pool)
}

// Server is a running gramDAV instance minus its listener.
type Server struct {
	pool    *pgxpool.Pool
	held    *pgx.Conn // holds db.LockWorkers and db.LockServe
	log     *slog.Logger
	handler http.Handler
	workers *worker.Manager
	content *content.Store
	stop    context.CancelFunc
	bg      *sync.WaitGroup // background loops, stopped by stop
}

// Open loads the master key, connects to the database, applies pending
// migrations, connects the Workers and builds the HTTP handler. It refuses
// to start without the master key file, without a backup directory unless
// backups are turned off ([backup] enabled = false), when a Worker session
// cannot be decrypted with the master key, or when another process is
// connected to the Workers:
// another serve, or a command such as `gramdav channel sync` (a Worker's
// Telegram session must not be used by two processes at once).
func Open(ctx context.Context, cfg config.Config, opts Options) (*Server, error) {
	key, err := masterkey.Load(cfg.MasterKeyFile)
	if err != nil {
		return nil, err
	}
	if cfg.Backup.Enabled && cfg.Backup.Dir == "" {
		return nil, errors.New("no backup directory: set dir in the [backup] section to a directory on another physical disk than the database, " +
			"or set enabled = false there to run without metadata backups (losing the database then loses every file)")
	}
	log := opts.logger()
	pool, err := db.Connect(ctx, cfg.Database.URL, db.Options{QueryTracer: opts.QueryTracer})
	if err != nil {
		return nil, err
	}
	applied, err := db.Migrate(ctx, pool)
	if err != nil {
		pool.Close()
		return nil, err
	}
	for _, m := range applied {
		log.Info("applied database migration", "migration", m)
	}
	held, err := holdWorkers(ctx, cfg.Database.URL, pool)
	if err != nil {
		pool.Close()
		return nil, err
	}
	release := func() {
		held.Close(context.WithoutCancel(ctx))
		pool.Close()
	}
	workers, err := worker.Open(ctx, worker.Deps{
		Pool: pool, Key: key, Telegram: opts.Network(cfg), Config: cfg, Log: log,
	})
	if err != nil {
		release()
		return nil, err
	}
	files := tree.NewStore(pool)
	sched, err := schedule.New(ctx, schedule.Options{
		Workers: workers.Workers, Pool: pool, Config: cfg, MaxInPlaceWait: opts.MaxInPlaceWait, Now: opts.Now, Log: log,
	})
	if err != nil {
		workers.Close()
		release()
		return nil, err
	}
	reads := metrics.NewReads()
	contents, err := content.New(ctx, content.Options{
		Tree:               files,
		Pool:               pool,
		Schedule:           sched,
		MaxMessages:        cfg.Channels.MaxMessages,
		Wait:               opts.ClientWait,
		SendGrace:          opts.SendGrace,
		Key:                key,
		Encrypt:            cfg.Encryption.Enabled,
		SpoolDir:           cfg.Upload.SpoolDir,
		RepeatedMoveWindow: time.Duration(cfg.Upload.RepeatedMoveWindow),
		IdleTimeout:        time.Duration(cfg.Upload.IdleTimeout),
		ReadAhead:          cfg.Read.ReadAhead,
		ResendAfter:        time.Duration(cfg.Read.ResendAfter),
		MultiWorkerReads:   cfg.Read.MultiWorker,
		OnBlockRead:        reads.Observe,
		Now:                opts.Now,
		WriteSpool:         opts.WriteSpool,
		Log:                log,
	})
	if err != nil {
		workers.Close()
		release()
		return nil, err
	}
	refresh := opts.WorkerRefresh
	if refresh <= 0 {
		refresh = DefaultWorkerRefresh
	}
	runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	var bg sync.WaitGroup
	bg.Go(func() { workers.Run(runCtx, refresh) })
	backups := backup.NewScheduler(cfg.Database.URL, cfg.Backup, log)
	bg.Go(func() { backups.Run(runCtx) })

	purgeEvery := opts.PurgeInterval
	if purgeEvery <= 0 {
		purgeEvery = DefaultPurgeInterval
	}
	purger := retention.New(retention.Options{
		Tree: files, Pool: pool, Schedule: sched, Period: time.Duration(cfg.Retention.Period), Now: opts.Now, Log: log,
	})
	bg.Go(func() { purger.Run(runCtx, purgeEvery) })
	checks := integrity.New(integrity.Options{
		Pool: pool, Schedule: sched, Interval: time.Duration(cfg.Integrity.Interval), Log: log,
	})
	bg.Go(func() { checks.Run(runCtx) })
	bg.Go(func() { checks.Serve(runCtx, held) })
	dav := &webdav.Handler{
		Tree:        files,
		Content:     contents,
		Credentials: credential.NewStore(pool),
		Quota:       int64(cfg.WebDAV.Quota),
		MaxPutSize:  int64(cfg.WebDAV.MaxPutSize),
		Log:         log,
	}
	mux := http.NewServeMux()
	mux.Handle("/dav/", dav)
	mux.Handle("/metrics", metrics.Handler(metrics.Sources{
		Pool: pool, Config: cfg, Workers: workers, Schedule: sched, Content: contents, Reads: reads, Backups: backups, Log: log,
	}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := pool.Ping(ctx); err != nil {
			log.Warn("health check: database unavailable", "err", err)
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		infos, err := worker.List(ctx, pool, cfg)
		if err != nil {
			log.Warn("health check: list Workers", "err", err)
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		damaged, err := integrity.CountDamaged(ctx, pool)
		if err != nil {
			log.Warn("health check: count damaged files", "err", err)
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
		fmt.Fprintln(w, "database: ok")
		connected := 0
		var disabled []worker.Info
		for _, i := range infos {
			switch workers.State(i) {
			case worker.Connected:
				connected++
			case worker.Disabled:
				disabled = append(disabled, i)
			}
		}
		fmt.Fprintf(w, "workers connected: %d\n", connected)
		for _, i := range disabled {
			fmt.Fprintf(w, "worker %s %s\n", i.Name, i.DisabledStatus())
		}
		fmt.Fprintln(w, backups.Status())
		fmt.Fprintf(w, "damaged files: %d\n", damaged)
	})
	var handler http.Handler = mux
	if opts.Middleware != nil {
		handler = opts.Middleware(mux)
	}
	return &Server{pool: pool, held: held, log: log, handler: handler, workers: workers, content: contents, stop: stop, bg: &bg}, nil
}

// holdWorkers takes the locks serve holds while it runs (db.LockWorkers,
// db.LockServe), or tells who holds them.
func holdWorkers(ctx context.Context, url string, pool *pgxpool.Pool) (*pgx.Conn, error) {
	held, err := db.Hold(ctx, url, db.LockWorkers, db.LockServe)
	if !errors.Is(err, db.ErrLocked) {
		return held, err
	}
	serving, herr := db.Held(ctx, pool, db.LockServe)
	switch {
	case herr != nil:
		return nil, herr
	case serving:
		return nil, errors.New("gramdav serve is already running on this database")
	default:
		return nil, errors.New("a gramdav command is connected to the Workers (`gramdav check`, `channel create` or `channel sync`); start serve when it has ended")
	}
}

// Handler returns the HTTP handler for the WebDAV and health endpoints.
func (s *Server) Handler() http.Handler { return s.handler }

// Serve serves HTTP on ln until ctx is cancelled, then shuts down gracefully.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: time.Minute,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	s.log.Info("serving", "addr", ln.Addr().String())
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Close stops background work, disconnects the Workers, then lets other
// processes connect them, and releases the database pool. Call it after
// Serve returns.
func (s *Server) Close() {
	s.stop()
	s.bg.Wait()
	s.content.Close()
	s.workers.Close()
	s.held.Close(context.Background())
	s.pool.Close()
}
