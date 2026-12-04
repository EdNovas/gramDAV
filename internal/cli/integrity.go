package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"

	"gramdav/internal/db"
	"gramdav/internal/integrity"
	"gramdav/internal/schedule"
	"gramdav/internal/worker"
)

// check runs `gramdav check`: one integrity check, now. While serve runs,
// serve runs it (only one process may be connected to the Workers);
// otherwise the command connects the Workers itself.
func (c command) check(ctx context.Context, args []string) error {
	fs, cfgPath := c.flagSet("check")
	cfg, err := loadConfig(fs, cfgPath, args, 0)
	if err != nil {
		return err
	}
	d, done, err := c.workerDeps(ctx, cfg)
	if err != nil {
		return err
	}
	defer done()
	var r integrity.Report
	held, err := holdWorkers(ctx, d)
	switch {
	case errors.Is(err, errServing):
		r, err = integrity.Request(ctx, cfg.Database.URL)
	case err != nil:
		return err
	default:
		defer held.Close(context.WithoutCancel(ctx))
		r, err = checkHere(ctx, d)
	}
	if errors.Is(err, integrity.ErrRunning) {
		return err
	}
	if !r.Finished.IsZero() {
		fmt.Fprintf(c.stdout, "checked %s in %s: %d lost", count(r.Checked, "slice message"), count(int64(r.Channels), "storage channel"), r.Lost)
		if r.Unchecked > 0 {
			fmt.Fprintf(c.stdout, ", %d not checked", r.Unchecked)
		}
		fmt.Fprintf(c.stdout, "; %s\n", count(int64(r.Damaged), "damaged file"))
	}
	if err != nil {
		return fmt.Errorf("integrity check incomplete: %w", err)
	}
	if r.Damaged > 0 {
		fmt.Fprintln(c.stderr, "list them with `gramdav damaged`")
	}
	return nil
}

// checkHere runs an integrity check with this process's own connections to
// the Workers.
func checkHere(ctx context.Context, d worker.Deps) (integrity.Report, error) {
	m, err := worker.Open(ctx, d)
	if err != nil {
		return integrity.Report{}, err
	}
	defer m.Close()
	sched, err := schedule.New(ctx, schedule.Options{Workers: m.Workers, Pool: d.Pool, Config: d.Config, Log: d.Log})
	if err != nil {
		return integrity.Report{}, err
	}
	return integrity.New(integrity.Options{Pool: d.Pool, Schedule: sched, Log: d.Log}).Check(ctx)
}

// damaged runs `gramdav damaged`: lists the damaged files.
func (c command) damaged(ctx context.Context, args []string) error {
	fs, cfgPath := c.flagSet("damaged")
	cfg, err := loadConfig(fs, cfgPath, args, 0)
	if err != nil {
		return err
	}
	pool, err := db.Connect(ctx, cfg.Database.URL, db.Options{})
	if err != nil {
		return err
	}
	defer pool.Close()
	files, err := integrity.Damaged(ctx, pool)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PATH\tSIZE\tSLICES\tLOST\tCHANNEL")
	for _, f := range files {
		lost := make([]string, len(f.Lost))
		for i, n := range f.Lost {
			lost[i] = strconv.Itoa(n)
		}
		fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\n", f.Path, f.Size, f.Slices, strings.Join(lost, ","), strings.Join(f.Channels, ","))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(c.stderr, count(int64(len(files)), "damaged file"))
	return nil
}

// count writes n and noun, plural unless n is 1.
func count(n int64, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.FormatInt(n, 10) + " " + noun + "s"
}
