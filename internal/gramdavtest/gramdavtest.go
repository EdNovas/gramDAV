// Package gramdavtest runs a real gramDAV server in-process for tests.
//
// [Start] creates a fresh database (see testenv), writes a config file,
// runs `gramdav init` through the real command line, and serves the same
// handler `gramdav serve` builds (app.Open) on 127.0.0.1:0. Tests then drive
// it with the real rclone ([Server.Rclone]) or with raw HTTP requests
// ([Server.Do]), and manage access credentials through the command line
// ([Server.CLI], [Server.AddCredential]).
//
// Later tickets extend [Start] through options: config changes go through
// [WithConfig]; test doubles and clocks go through app.Options, exposed by
// adding Option fields here.
package gramdavtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"gramdav/internal/app"
	"gramdav/internal/cli"
	"gramdav/internal/config"
	"gramdav/internal/telegram/fake"
	"gramdav/internal/testenv"
)

// Server is a gramDAV instance running inside the test process.
type Server struct {
	// URL is the server's base URL, such as http://127.0.0.1:54321.
	URL string
	// ConfigPath is the config file the server was started from.
	ConfigPath string
	// Config is the loaded config.
	Config config.Config
	// Telegram is the fake Telegram the server and its command line use.
	Telegram *fake.Telegram
	// Clock is the server's clock; tests move it forward.
	Clock *Clock
	// SpoolDisk is the disk the server's spool is on; tests fill it.
	SpoolDisk *SpoolDisk

	statements statementCounter
	logger     *slog.Logger
	phones     map[string]string
	// app is what the server opens with; stop stops the running server.
	app  app.Options
	stop func(testing.TB)
}

// Credential is an access credential with its password.
type Credential struct {
	Name     string
	Password string
}

type options struct {
	configure     []func(*config.Config)
	workerRefresh time.Duration
	clientWait    time.Duration
	purgeInterval time.Duration
	inPlace       time.Duration
	middleware    func(http.Handler) http.Handler
	workers       []string
}

// Option changes how Start sets up the server.
type Option func(*options)

// WithConfig lets a test change the config before the server starts.
func WithConfig(f func(*config.Config)) Option {
	return func(o *options) { o.configure = append(o.configure, f) }
}

// WithWorkerRefresh makes the server refresh its Workers (limits from
// Telegram, Workers logged in or disabled meanwhile) every d.
func WithWorkerRefresh(d time.Duration) Option {
	return func(o *options) { o.workerRefresh = d }
}

// WithClientWait shortens how long a request waits for Telegram before the
// server answers 503 (4 minutes in production).
func WithClientWait(d time.Duration) Option {
	return func(o *options) { o.clientWait = d }
}

// WithWorkers logs in a Worker for each name before the server starts, each
// with its own account in the fake Telegram (see Server.Phone), and runs
// `gramdav channel create`, so the server starts with Workers and storage
// channels.
func WithWorkers(names ...string) Option {
	return func(o *options) { o.workers = append(o.workers, names...) }
}

// WithPurgeInterval makes the server look for content whose retention
// period is over every d (hourly in production).
func WithPurgeInterval(d time.Duration) Option {
	return func(o *options) { o.purgeInterval = d }
}

// WithMaxInPlaceWait shortens the longest flood wait an upload waits out
// with the same Worker (4 minutes in production); longer ones make it
// switch Workers.
func WithMaxInPlaceWait(d time.Duration) Option {
	return func(o *options) { o.inPlace = d }
}

// WithMiddleware wraps the server's HTTP handler with mw, which sees every
// request first, to inject faults between client and server.
func WithMiddleware(mw func(http.Handler) http.Handler) Option {
	return func(o *options) { o.middleware = mw }
}

// Clock is a clock that runs with the real one and that a test can move
// forward.
type Clock struct{ offset atomic.Int64 }

// Now returns the clock's time.
func (c *Clock) Now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) { c.offset.Add(int64(d)) }

// SpoolDisk is the disk a test server's spool is on, as far as the server
// can tell: it has room for everything until a test fills it.
type SpoolDisk struct {
	mu   sync.Mutex
	full bool
	room int64 // while full, the bytes that still fit
}

// Fill makes the disk full once room more bytes are written to the spool:
// a write past them writes what fits and fails with ENOSPC, until Free.
func (d *SpoolDisk) Fill(room int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.full, d.room = true, room
}

// Free makes room for everything again.
func (d *SpoolDisk) Free() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.full = false
}

// writeAt writes b at off of the spool file f, as far as there is room.
func (d *SpoolDisk) writeAt(f *os.File, b []byte, off int64) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.full {
		return f.WriteAt(b, off)
	}
	n, err := f.WriteAt(b[:min(int64(len(b)), d.room)], off)
	d.room -= int64(n)
	if err == nil && n < len(b) {
		err = &os.PathError{Op: "write", Path: f.Name(), Err: syscall.ENOSPC}
	}
	return n, err
}

// DefaultQuota is the quota a test server reports unless WithConfig changes it.
const DefaultQuota config.Size = 1 << 40

// Start starts a gramDAV server for the duration of the test. It skips the
// test when the test database is not configured.
func Start(t testing.TB, opts ...Option) *Server {
	t.Helper()
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	dir := t.TempDir()
	cfg := config.Default()
	cfg.MasterKeyFile = "master.key"
	cfg.Database = config.Database{URL: testenv.Database(t)}
	cfg.HTTP = config.HTTP{Listen: "127.0.0.1:0"}
	cfg.WebDAV.Quota = DefaultQuota
	cfg.Upload.SpoolDir = "spool" // next to the config file
	cfg.Backup.Enabled = false    // tests that back up turn it on with a dir
	for _, f := range o.configure {
		f(&cfg)
	}
	s := &Server{
		ConfigPath: filepath.Join(dir, "gramdav.toml"),
		Telegram:   fake.New(),
		Clock:      &Clock{},
		SpoolDisk:  &SpoolDisk{},
		logger:     slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug})),
		phones:     map[string]string{},
	}
	if err := config.Write(s.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CLI(t, "init"); err != nil {
		t.Fatalf("gramdav init: %v", err)
	}
	loaded, err := config.Load(s.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	s.Config = loaded
	for _, name := range o.workers {
		s.LoginWorker(t, name)
	}
	if len(o.workers) > 0 {
		if _, err := s.CLI(t, "channel", "create"); err != nil {
			t.Fatalf("gramdav channel create: %v", err)
		}
	}

	s.app = app.Options{
		Logger:         s.logger,
		QueryTracer:    &s.statements,
		Telegram:       s.Telegram,
		WorkerRefresh:  o.workerRefresh,
		ClientWait:     o.clientWait,
		SendGrace:      2 * time.Second,
		Now:            s.Clock.Now,
		PurgeInterval:  o.purgeInterval,
		MaxInPlaceWait: o.inPlace,
		Middleware:     o.middleware,
		WriteSpool:     s.SpoolDisk.writeAt,
	}
	t.Cleanup(func() {
		if s.stop != nil {
			s.stop(t)
		}
	})
	s.serve(t, "127.0.0.1:0")
	return s
}

// Reopen starts a second server with this server's config, master key and
// fake Telegram, but on the database at databaseURL, which must already hold
// gramDAV's metadata (a restored backup, for example). It does not run init.
func (s *Server) Reopen(t testing.TB, databaseURL string) *Server {
	t.Helper()
	cfg := s.Config
	cfg.Database.URL = databaseURL
	cfg.Upload.SpoolDir = "spool" // its own, next to its config file
	r := &Server{
		ConfigPath: filepath.Join(t.TempDir(), "gramdav.toml"),
		Telegram:   s.Telegram,
		Clock:      s.Clock,
		SpoolDisk:  s.SpoolDisk,
		logger:     s.logger,
		phones:     s.phones,
		app:        s.app,
	}
	if err := config.Write(r.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(r.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	r.Config = loaded
	t.Cleanup(func() {
		if r.stop != nil {
			r.stop(t)
		}
	})
	r.serve(t, "127.0.0.1:0")
	return r
}

// serve opens the server with s.Config and serves it on addr.
func (s *Server) serve(t testing.TB, addr string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv, err := app.Open(ctx, s.Config, s.app)
	if err != nil {
		cancel()
		t.Fatalf("start gramdav: %v", err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		cancel()
		srv.Close()
		t.Fatal(err)
	}
	s.URL = "http://" + ln.Addr().String()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	s.stop = func(t testing.TB) {
		s.stop = nil
		cancel()
		if err := <-done; err != nil {
			t.Errorf("gramdav serve: %v", err)
		}
		srv.Close()
	}
}

// Stop stops the server, as an admin stopping `gramdav serve` would.
// Restart starts it again.
func (s *Server) Stop(t testing.TB) {
	t.Helper()
	if s.stop != nil {
		s.stop(t)
	}
}

// OpenSecond opens a second server with this server's config, changed by
// changes, as a second `gramdav serve` would, closes it again if it opened,
// and returns the error it failed with.
func (s *Server) OpenSecond(t testing.TB, changes ...func(*config.Config)) error {
	t.Helper()
	cfg := s.Config
	for _, f := range changes {
		f(&cfg)
	}
	srv, err := app.Open(context.Background(), cfg, s.app)
	if err == nil {
		srv.Close()
	}
	return err
}

// Restart stops the server unless it is stopped and starts it again on the
// same address, with the same database, master key and fake Telegram, as an
// admin restarting `gramdav serve` would. changes are applied to the config
// file first.
func (s *Server) Restart(t testing.TB, changes ...func(*config.Config)) {
	t.Helper()
	s.Stop(t)
	cfg := s.Config
	for _, f := range changes {
		f(&cfg)
	}
	if err := config.Write(s.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(s.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	s.Config = loaded
	s.serve(t, strings.TrimPrefix(s.URL, "http://"))
}

// CLI runs a gramdav command against this server's config and fake
// Telegram, for example s.CLI(t, "credential", "list"). It returns standard
// output.
func (s *Server) CLI(t testing.TB, args ...string) (string, error) {
	t.Helper()
	return s.CLIInput(t, "", args...)
}

// CLIInput is CLI with input as standard input.
func (s *Server) CLIInput(t testing.TB, input string, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	env := cli.Env{
		Stdin:  strings.NewReader(input),
		Stdout: &stdout,
		Stderr: &stderr,
		App:    app.Options{Logger: s.logger, Telegram: s.Telegram},
	}
	err := env.Run(context.Background(), append([]string{"-config", s.ConfigPath}, args...))
	if err != nil {
		t.Logf("gramdav %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), err
}

// AddCredential adds an access credential through `gramdav credential add`.
func (s *Server) AddCredential(t testing.TB, name string, readOnly bool) Credential {
	t.Helper()
	args := []string{"credential", "add"}
	if readOnly {
		args = append(args, "-read-only")
	}
	out, err := s.CLI(t, append(args, name)...)
	if err != nil {
		t.Fatalf("add credential %s: %v", name, err)
	}
	return Credential{Name: name, Password: strings.TrimSpace(out)}
}

// Phone is the phone number of the fake Telegram account behind the Worker
// name, for fault injection such as s.Telegram.RevokeSessions(s.Phone("alice")).
func (s *Server) Phone(worker string) string {
	if p, ok := s.phones[worker]; ok {
		return p
	}
	panic("gramdavtest: no Worker " + worker)
}

// LoginWorker adds an account to the fake Telegram and logs it in as the
// Worker name through `gramdav worker login`. A server that is already
// running picks the Worker up at its next Worker refresh.
func (s *Server) LoginWorker(t testing.TB, name string) {
	t.Helper()
	phone := fmt.Sprintf("+1555%07d", len(s.phones)+1)
	s.Telegram.AddAccount(fake.Account{Phone: phone})
	if _, err := s.CLIInput(t, phone+"\n"+fake.LoginCode+"\n", "worker", "login", name); err != nil {
		t.Fatalf("gramdav worker login %s: %v", name, err)
	}
	s.phones[name] = phone
}

// FilesURL is the WebDAV endpoint URL for user, without a trailing slash.
func (s *Server) FilesURL(user string) string {
	return s.URL + "/dav/files/" + url.PathEscape(user)
}

// Rclone returns an rclone with one remote per credential, named after the
// credential, so that rclone "alice:dir" addresses dir as alice.
func (s *Server) Rclone(t testing.TB, creds ...Credential) *testenv.Rclone {
	t.Helper()
	rc := testenv.NewRclone(t)
	for _, c := range creds {
		rc.AddWebDAVRemote(t, c.Name, s.FilesURL(c.Name), c.Name, c.Password)
	}
	return rc
}

// Statements is the number of database statements the server has run so far.
func (s *Server) Statements() int64 { return s.statements.n.Load() }

// Response is a buffered HTTP response.
type Response struct {
	Status int
	Header http.Header
	Body   string
}

// Do sends one HTTP request to the server. target is a path such as
// "/dav/files/alice/a.txt", sent as is. cred may be nil to send no
// credentials. header holds extra headers.
func (s *Server) Do(t testing.TB, method, target string, cred *Credential, header map[string]string, body string) Response {
	t.Helper()
	req, err := http.NewRequest(method, s.URL+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body == "" {
		req.Body, req.ContentLength = http.NoBody, 0
	}
	if cred != nil {
		req.SetBasicAuth(cred.Name, cred.Password)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("%s %s: read body: %v", method, target, err)
	}
	return Response{Status: resp.StatusCode, Header: resp.Header, Body: string(b)}
}

type statementCounter struct{ n atomic.Int64 }

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (c *statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
