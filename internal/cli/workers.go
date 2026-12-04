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

	"golang.org/x/term"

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
	network, err := c.app.Network(cfg)
	if err != nil {
		return worker.Deps{}, nil, err
	}
	pool, err := db.Connect(ctx, cfg.Database.URL, db.Options{})
	if err != nil {
		return worker.Deps{}, nil, err
	}
	d := worker.Deps{Pool: pool, Key: key, Telegram: network, Config: cfg, Log: c.logger()}
	return d, pool.Close, nil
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

func workerStatus(w worker.Info) string {
	if w.Active() {
		return "active"
	}
	return fmt.Sprintf("disabled since %s: %s", w.DisabledAt.Local().Format("2006-01-02 15:04"), w.DisabledReason)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func (c command) channel(ctx context.Context, args []string) error {
	return errors.New("channel: not implemented")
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
