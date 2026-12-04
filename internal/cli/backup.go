package cli

import (
	"context"
	"fmt"

	"gramdav/internal/backup"
	"gramdav/internal/config"
)

func (c command) backup(ctx context.Context, args []string) error {
	fs, cfgPath := c.flagSet("backup")
	cfg, err := loadConfig(fs, cfgPath, args, 0)
	if err != nil {
		return err
	}
	res, err := backup.Run(ctx, cfg.Database.URL, cfg.Backup)
	if res.File != "" {
		fmt.Fprintf(c.stdout, "wrote backup %s (%s)\n", res.File, config.Size(res.Size))
	}
	for _, p := range res.Deleted {
		fmt.Fprintf(c.stdout, "deleted backup %s, older than %s\n", p, cfg.Backup.Retention)
	}
	return err
}
