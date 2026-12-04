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

Every command takes -config PATH (default $GRAMDAV_CONFIG, else ` + DefaultConfigPath + `).
`

// UsageError means the command line was wrong; the process should exit 2.
type UsageError struct{ msg string }

func (e UsageError) Error() string { return e.msg }

func usageErrorf(format string, args ...any) error {
	return UsageError{msg: fmt.Sprintf(format, args...)}
}

// Run runs the gramdav command line in args (without the program name).
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return usageErrorf("no command given")
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "init":
		return runInit(ctx, rest, stdout, stderr)
	case "migrate":
		return runMigrate(ctx, rest, stdout, stderr)
	case "serve":
		return runServe(ctx, rest, stderr)
	case "credential":
		return runCredential(ctx, rest, stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	}
	fmt.Fprint(stderr, usage)
	return usageErrorf("unknown command %q", cmd)
}

func newFlagSet(name string, stderr io.Writer) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	def := os.Getenv("GRAMDAV_CONFIG")
	if def == "" {
		def = DefaultConfigPath
	}
	return fs, fs.String("config", def, "config file `path`")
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

func runInit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, cfgPath := newFlagSet("init", stderr)
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	applied, err := app.Init(ctx, cfg)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "created master key file %s\n", cfg.MasterKeyFile)
	fmt.Fprintln(stdout, "keep an offline copy of it: without it, encrypted files cannot be read")
	printApplied(stdout, applied)
	return nil
}

func runMigrate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, cfgPath := newFlagSet("migrate", stderr)
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	applied, err := app.Migrate(ctx, cfg)
	if err != nil {
		return err
	}
	printApplied(stdout, applied)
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

func runServe(ctx context.Context, args []string, stderr io.Writer) error {
	fs, cfgPath := newFlagSet("serve", stderr)
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	srv, err := app.Open(ctx, cfg, app.Options{Logger: log})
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

func runCredential(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usageErrorf("credential: want add, list or remove")
	}
	sub, args := args[0], args[1:]
	fs, cfgPath := newFlagSet("credential "+sub, stderr)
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
	if err := parse(fs, args, nargs); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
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
		access := "read-write"
		if *readOnly {
			access = "read-only"
		}
		fmt.Fprintf(stderr, "added %s access credential %q; its password (shown only now) is:\n", access, name)
		fmt.Fprintln(stdout, password)
		return nil
	case "list":
		creds, err := store.List(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tACCESS\tCREATED")
		for _, c := range creds {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", c.Name, c.Access(), c.CreatedAt.Local().Format("2006-01-02 15:04"))
		}
		return tw.Flush()
	default: // remove
		if err := store.Remove(ctx, fs.Arg(0)); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "removed access credential %q\n", fs.Arg(0))
		return nil
	}
}

// IsUsage reports whether err is a command line usage error.
func IsUsage(err error) bool {
	var u UsageError
	return errors.As(err, &u)
}
