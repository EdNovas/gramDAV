package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"

	"gramdav/internal/config"
	"gramdav/internal/db"
	"gramdav/internal/tree"
)

// restore lists content in the retention period, or puts some back into the
// tree. It only needs the database, so it works while serve runs.
func (c command) restore(ctx context.Context, args []string) error {
	list := len(args) > 0 && args[0] == "list"
	name := "restore"
	if list {
		name, args = "restore list", args[1:]
	}
	fs, cfgPath := c.flagSet(name)
	var to *string
	var overwrite *bool
	if !list {
		to = fs.String("to", "", "restore to this `path` instead of the original one (one ID only)")
		overwrite = fs.Bool("overwrite", false, "replace a file at the destination; its content is retained in turn")
	}
	if err := fs.Parse(args); err != nil {
		return UsageError{msg: err.Error()}
	}
	var (
		under, dst tree.Path
		ids        []int64
		err        error
	)
	switch {
	case list && fs.NArg() > 1:
		return usageErrorf("restore list: want at most one path, got %d arguments", fs.NArg())
	case list && fs.NArg() == 1:
		if under, err = parseTreePath(fs.Arg(0)); err != nil {
			return UsageError{msg: "restore list: " + err.Error()}
		}
	case list:
	case fs.NArg() == 0:
		return usageErrorf("restore: want the IDs of the content to restore (see `gramdav restore list`)")
	default:
		for _, a := range fs.Args() {
			id, err := strconv.ParseInt(a, 10, 64)
			if err != nil || id <= 0 {
				return usageErrorf("restore: %q is not a content ID (see `gramdav restore list`)", a)
			}
			ids = append(ids, id)
		}
		if *to == "" {
			break
		}
		if len(ids) != 1 {
			return usageErrorf("restore: -to takes exactly one ID")
		}
		if dst, err = parseTreePath(*to); err != nil {
			return UsageError{msg: "restore -to: " + err.Error()}
		}
		if len(dst) == 0 {
			return usageErrorf("restore -to: the root directory cannot be a file")
		}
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
	store := tree.NewStore(pool)

	if list {
		retained, err := store.Retained(ctx, under)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tDELETED\tSIZE\tPATH")
		for _, r := range retained {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", r.ID, r.DeletedAt.Local().Format("2006-01-02 15:04:05"),
				config.Size(r.Size), showPath(r.Path))
		}
		return tw.Flush()
	}
	var errs []error
	for _, id := range ids {
		p, err := store.Restore(ctx, id, dst, *overwrite)
		switch {
		case errors.Is(err, tree.ErrExists):
			err = fmt.Errorf("%s exists; restore with -overwrite to replace it, or elsewhere with -to PATH", showPath(p))
		case errors.Is(err, tree.ErrIsDir):
			err = fmt.Errorf("%s is a directory", showPath(p))
		case errors.Is(err, tree.ErrNoParent):
			err = fmt.Errorf("a file is in the way of the directories above %s", showPath(p))
		case errors.Is(err, tree.ErrNotRetained):
			err = fmt.Errorf("%w (see `gramdav restore list`)", err)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("restore %d: %w", id, err))
			continue
		}
		fmt.Fprintf(c.stdout, "restored %d to %s\n", id, showPath(p))
	}
	return errors.Join(errs...)
}

// parseTreePath parses a path in the tree such as /dir/file, as WebDAV
// clients see it below /dav/files/<user>/. Leading, trailing and repeated
// slashes do not matter.
func parseTreePath(s string) (tree.Path, error) {
	var p tree.Path
	for _, c := range strings.Split(s, "/") {
		switch c {
		case "":
		case ".", "..":
			return nil, fmt.Errorf("path %q must not contain . or ..", s)
		default:
			p = append(p, c)
		}
	}
	return p, nil
}

func showPath(p tree.Path) string { return "/" + strings.Join(p, "/") }
