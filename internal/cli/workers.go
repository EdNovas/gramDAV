package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/jackc/pgx/v5"
	"golang.org/x/term"

	"gramdav/internal/channel"
	"gramdav/internal/config"
	"gramdav/internal/db"
	"gramdav/internal/masterkey"
	"gramdav/internal/worker"
)

func (c command) logger() *slog.Logger {
	if c.app.Logger != nil {
		return c.app.Logger
	}
	return slog.New(slog.NewTextHandler(c.stderr, nil))
}

// workerDeps opens what Worker and channel commands need. Call the returned
// function when done.
func (c command) workerDeps(ctx context.Context, cfg config.Config) (worker.Deps, func(), error) {
	key, err := masterkey.Load(cfg.MasterKeyFile)
	if err != nil {
		return worker.Deps{}, nil, err
	}
	pool, err := db.Connect(ctx, cfg.Database.URL, db.Options{})
	if err != nil {
		return worker.Deps{}, nil, err
	}
	d := worker.Deps{Pool: pool, Key: key, Telegram: c.app.Network(cfg), Config: cfg, Log: c.logger()}
	return d, pool.Close, nil
}

// errServing means `gramdav serve` is running, connected to the Workers.
var errServing = errors.New("gramdav serve is running")

// holdWorkers takes db.LockWorkers for a command that connects the
// Workers, so that neither serve nor another such command connects them
// meanwhile: a Worker's Telegram session must not be used by two processes
// at once. It fails with errServing while serve runs. Close the connection
// it returns when done with the Workers.
func holdWorkers(ctx context.Context, d worker.Deps) (*pgx.Conn, error) {
	held, err := db.Hold(ctx, d.Config.Database.URL, db.LockWorkers)
	if !errors.Is(err, db.ErrLocked) {
		return held, err
	}
	serving, err := db.Held(ctx, d.Pool, db.LockServe)
	switch {
	case err != nil:
		return nil, err
	case serving:
		return nil, errServing
	default:
		return nil, errors.New("another gramdav command is connected to the Workers; try again when it has ended")
	}
}

func (c command) worker(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageErrorf("worker: want login or list")
	}
	sub, args := args[0], args[1:]
	fs, cfgPath := c.flagSet("worker " + sub)
	switch sub {
	case "login":
		cfg, err := loadConfig(fs, cfgPath, args, 1)
		if err != nil {
			return err
		}
		d, done, err := c.workerDeps(ctx, cfg)
		if err != nil {
			return err
		}
		defer done()
		name := fs.Arg(0)
		info, err := worker.Login(ctx, d, name, newPrompter(c.stdin, c.stderr))
		if err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "logged in Worker %s: Telegram user %d, DC %d, Premium %s, upload limit %s, slice size %s\n",
			info.Name, info.UserID, info.DC, yesNo(info.Premium), config.Size(info.UploadLimit), config.Size(info.SliceSize))
		if info.SliceCapped() {
			fmt.Fprintf(c.stderr, "warning: the configured slice size %s exceeds the upload limit; %s is used\n",
				config.Size(info.ConfiguredSliceSize), config.Size(info.SliceSize))
		}
		return nil
	case "list":
		cfg, err := loadConfig(fs, cfgPath, args, 0)
		if err != nil {
			return err
		}
		pool, err := db.Connect(ctx, cfg.Database.URL, db.Options{})
		if err != nil {
			return err
		}
		defer pool.Close()
		workers, err := worker.List(ctx, pool, cfg)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tDC\tPREMIUM\tSLICE\tLIMIT\tSTATUS")
		for _, w := range workers {
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\n", w.Name, w.DC, yesNo(w.Premium),
				config.Size(w.SliceSize), config.Size(w.UploadLimit), workerStatus(w))
		}
		return tw.Flush()
	}
	return usageErrorf("worker: unknown subcommand %q; want login or list", sub)
}

// workerStatus is a Worker's STATUS in `gramdav worker list`. A command
// cannot tell whether serve has an active Worker connected; /healthz and
// the metrics can (worker.Manager.State).
func workerStatus(w worker.Info) string {
	if w.Active() {
		return "active"
	}
	return w.DisabledStatus()
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func (c command) channel(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageErrorf("channel: want create, sync or list")
	}
	sub, args := args[0], args[1:]
	fs, cfgPath := c.flagSet("channel " + sub)
	switch sub {
	case "create", "sync":
	case "list":
		cfg, err := loadConfig(fs, cfgPath, args, 0)
		if err != nil {
			return err
		}
		pool, err := db.Connect(ctx, cfg.Database.URL, db.Options{})
		if err != nil {
			return err
		}
		defer pool.Close()
		channels, err := channel.List(ctx, pool)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "TITLE\tTELEGRAM ID\tCREATOR\tWRITABLE\tMESSAGES\tUSED\tMEMBERS")
		for _, ch := range channels {
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%d\t%s\t%s\n", ch.Title, ch.TelegramID, ch.Creator,
				yesNo(ch.Writable(cfg.Channels.MaxMessages)), ch.Messages, config.Size(ch.UsedBytes), strings.Join(ch.Members, ","))
		}
		return tw.Flush()
	default:
		return usageErrorf("channel: unknown subcommand %q; want create, sync or list", sub)
	}

	cfg, err := loadConfig(fs, cfgPath, args, 0)
	if err != nil {
		return err
	}
	d, done, err := c.workerDeps(ctx, cfg)
	if err != nil {
		return err
	}
	defer done()
	held, err := holdWorkers(ctx, d)
	if errors.Is(err, errServing) {
		return fmt.Errorf("%w: stop `gramdav serve` first, run `gramdav channel %s`, then start serve again (a Worker's Telegram session must not be used by two processes at once)", err, sub)
	}
	if err != nil {
		return err
	}
	defer held.Close(context.WithoutCancel(ctx))
	m, err := worker.Open(ctx, d)
	if err != nil {
		return err
	}
	defer m.Close()
	workers := m.Workers()
	if len(workers) == 0 {
		return errors.New("no active Worker is connected; log one in with `gramdav worker login NAME`")
	}
	if sub == "create" {
		created, err := channel.Create(ctx, d.Pool, workers, d.Log)
		for _, ch := range created {
			fmt.Fprintf(c.stdout, "created storage channel %q (creator %s)\n", ch.Title, ch.Creator)
		}
		if len(created) == 0 && err == nil {
			fmt.Fprintf(c.stdout, "every active Worker already has %d storage channels\n", channel.PerWorker)
		}
		return err
	}
	if err := channel.Sync(ctx, d.Pool, workers, d.Log); err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, "every active Worker is a member and admin of every storage channel")
	return nil
}

// prompter asks for login details on out and reads them from in. When in is
// a terminal, input is not echoed. Nothing it reads is written anywhere.
type prompter struct {
	in    io.Reader
	lines *bufio.Reader
	out   io.Writer
}

func newPrompter(in io.Reader, out io.Writer) *prompter {
	return &prompter{in: in, lines: bufio.NewReader(in), out: out}
}

func (p *prompter) ask(what string) (string, error) {
	fmt.Fprintf(p.out, "%s: ", what)
	if f, ok := p.in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(p.out)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", strings.ToLower(what), err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	line, err := p.lines.ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		return "", fmt.Errorf("read %s: %w", strings.ToLower(what), err)
	}
	return strings.TrimSpace(line), nil
}

func (p *prompter) Phone(context.Context) (string, error) {
	return p.ask("Phone number in international format (not shown)")
}

func (p *prompter) Code(context.Context) (string, error) {
	return p.ask("Login code Telegram sent you (not shown)")
}

func (p *prompter) Password(context.Context) (string, error) {
	return p.ask("Two-step verification password (not shown)")
}
