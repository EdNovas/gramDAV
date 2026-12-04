// Package cli implements the gramdav command's subcommands. Run is the whole
// command line interface; cmd/gramdav only maps its error to an exit code,
// and tests call Run directly.
//
// To add a subcommand, add a case to Run, give it its own flag.FlagSet with a
// -config flag (configFlag), and list it in usage.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"

	"gramdav/internal/app"
	"gramdav/internal/config"
	"gramdav/internal/credential"
	"gramdav/internal/db"
)

// DefaultConfigPath is used when neither -config nor $GRAMDAV_CONFIG is set.
const DefaultConfigPath = "/etc/gramdav/gramdav.toml"

const usage = `Usage: gramdav <command> [flags]

Commands:
  init                         create the master key file and the database schema
  migrate                      apply pending database migrations
  serve                        serve WebDAV
  credential add [-read-only] NAME
                               add an access credential and print its password
  credential list              list access credentials
  credential remove NAME       remove an access credential
  worker login NAME            log a Telegram user account in as a Worker (asks
                               for phone number, login code and password)
  worker list                  list Workers with their DC, Premium, slice size,
                               upload limit and status
  channel create               create storage channels: 2 per active Worker that
                               has fewer, then run channel sync (stop serve first)
  channel sync                 make every active Worker a member and admin of
                               every storage channel; run it after adding a Worker
                               (stop serve first)
  channel list                 list storage channels
  restore list [PATH]          list deleted and overwritten content still in its
                               retention period (only from PATH and below)
  restore [-to PATH] [-overwrite] ID...
                               put content back at the path it was deleted from,
                               or at PATH; refuses to replace a file unless
                               -overwrite is given
  backup                       back the database up with pg_dump into [backup] dir,
                               then delete backups older than [backup] retention
  check                        check now that every slice message is still in its
                               storage channel; a running serve does it (serve also
                               does this periodically)
  damaged                      list damaged files: files with a lost slice

Every command takes -config PATH (default $GRAMDAV_CONFIG, else ` + DefaultConfigPath + `).
`

// UsageError means the command line was wrong; the process should exit 2.
type UsageError struct{ msg string }

func (e UsageError) Error() string { return e.msg }

func usageErrorf(format string, args ...any) error {
	return UsageError{msg: fmt.Sprintf(format, args...)}
}

// Run runs the gramdav command line in args (without the program name),
// reading from os.Stdin. -config may come before the command or after it.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return Env{Stdin: os.Stdin, Stdout: stdout, Stderr: stderr}.Run(ctx, args)
}

// Env is what the command line runs with. Tests set App.Telegram to the
// Telegram fake and Stdin to scripted answers.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	App            app.Options
}

// Run runs the gramdav command line in args (without the program name).
func (e Env) Run(ctx context.Context, args []string) error {
	stdout, stderr := e.Stdout, e.Stderr
	global := flag.NewFlagSet("gramdav", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	cfgPath := global.String("config", defaultConfigPath(), "")
	if err := global.Parse(args); err != nil {
		fmt.Fprint(stderr, usage)
		return UsageError{msg: err.Error()}
	}
	args = global.Args()
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return usageErrorf("no command given")
	}
	c := command{cfgPath: *cfgPath, stdin: e.Stdin, stdout: stdout, stderr: stderr, app: e.App}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "init":
		return c.init(ctx, rest)
	case "migrate":
		return c.migrate(ctx, rest)
	case "serve":
		return c.serve(ctx, rest)
	case "credential":
		return c.credential(ctx, rest)
	case "worker":
		return c.worker(ctx, rest)
	case "channel":
		return c.channel(ctx, rest)
	case "restore":
		return c.restore(ctx, rest)
	case "backup":
		return c.backup(ctx, rest)
	case "check":
		return c.check(ctx, rest)
	case "damaged":
		return c.damaged(ctx, rest)
	case "help":
		fmt.Fprint(stdout, usage)
		return nil
	}
	fmt.Fprint(stderr, usage)
	return usageErrorf("unknown command %q", cmd)
}

func defaultConfigPath() string {
	if p := os.Getenv("GRAMDAV_CONFIG"); p != "" {
		return p
	}
	return DefaultConfigPath
}

// command holds what every subcommand shares.
type command struct {
	cfgPath        string
	stdin          io.Reader
	stdout, stderr io.Writer
	app            app.Options
}

func (c command) flagSet(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	return fs, fs.String("config", c.cfgPath, "config file `path`")
}

func parse(fs *flag.FlagSet, args []string, nargs int) error {
	if err := fs.Parse(args); err != nil {
		return UsageError{msg: err.Error()}
	}
	if fs.NArg() != nargs {
		return usageErrorf("%s: want %d argument(s), got %d", fs.Name(), nargs, fs.NArg())
	}
	return nil
}

// loadConfig parses fs from args, expecting nargs positional arguments, and
// loads the config file.
func loadConfig(fs *flag.FlagSet, cfgPath *string, args []string, nargs int) (config.Config, error) {
	if err := parse(fs, args, nargs); err != nil {
		return config.Config{}, err
	}
	return config.Load(*cfgPath)
}

func (c command) init(ctx context.Context, args []string) error {
	fs, cfgPath := c.flagSet("init")
	cfg, err := loadConfig(fs, cfgPath, args, 0)
	if err != nil {
		return err
	}
	applied, err := app.Init(ctx, cfg)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "created master key file %s\n", cfg.MasterKeyFile)
	fmt.Fprintln(c.stdout, "keep an offline copy of it: without it, encrypted files cannot be read")
	printApplied(c.stdout, applied)
	return nil
}

func (c command) migrate(ctx context.Context, args []string) error {
	fs, cfgPath := c.flagSet("migrate")
	cfg, err := loadConfig(fs, cfgPath, args, 0)
	if err != nil {
		return err
	}
	applied, err := app.Migrate(ctx, cfg)
	if err != nil {
		return err
	}
	printApplied(c.stdout, applied)
	return nil
}

func printApplied(w io.Writer, applied []string) {
	if len(applied) == 0 {
		fmt.Fprintln(w, "database schema is up to date")
	}
	for _, m := range applied {
		fmt.Fprintf(w, "applied database migration %s\n", m)
	}
}

func (c command) serve(ctx context.Context, args []string) error {
	fs, cfgPath := c.flagSet("serve")
	cfg, err := loadConfig(fs, cfgPath, args, 0)
	if err != nil {
		return err
	}
	opts := c.app
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(c.stderr, nil))
	}
	srv, err := app.Open(ctx, cfg, opts)
	if err != nil {
		return err
	}
	defer srv.Close()
	ln, err := net.Listen("tcp", cfg.HTTP.Listen)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.Serve(ctx, ln)
}

func (c command) credential(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageErrorf("credential: want add, list or remove")
	}
	sub, args := args[0], args[1:]
	fs, cfgPath := c.flagSet("credential " + sub)
	var readOnly *bool
	nargs := 1
	switch sub {
	case "add":
		readOnly = fs.Bool("read-only", false, "the credential may only read")
	case "list":
		nargs = 0
	case "remove":
	default:
		return usageErrorf("credential: unknown subcommand %q; want add, list or remove", sub)
	}
	cfg, err := loadConfig(fs, cfgPath, args, nargs)
	if err != nil {
		return err
	}
	pool, err := db.Connect(ctx, cfg.Database.URL, db.Options{})
	if err != nil {
		return err
	}
	defer pool.Close()
	store := credential.NewStore(pool)

	switch sub {
	case "add":
		name := fs.Arg(0)
		password, err := store.Add(ctx, name, *readOnly)
		if err != nil {
			return err
		}
		access := credential.Credential{ReadOnly: *readOnly}.Access()
		fmt.Fprintf(c.stderr, "added %s access credential %q; its password, shown only now, is:\n", access, name)
		fmt.Fprintln(c.stdout, password)
		return nil
	case "list":
		creds, err := store.List(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tACCESS\tCREATED")
		for _, cr := range creds {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", cr.Name, cr.Access(), cr.CreatedAt.Local().Format("2006-01-02 15:04"))
		}
		return tw.Flush()
	default: // remove
		if err := store.Remove(ctx, fs.Arg(0)); err != nil {
			return err
		}
		fmt.Fprintf(c.stderr, "removed access credential %q\n", fs.Arg(0))
		return nil
	}
}

// IsUsage reports whether err is a command line usage error.
func IsUsage(err error) bool {
	var u UsageError
	return errors.As(err, &u)
}
