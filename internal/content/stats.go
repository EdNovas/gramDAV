package content

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Uploads is what is being uploaded now, for metrics.
type Uploads struct {
	// Chunked and Plain count the chunked uploads and plain PUTs in
	// progress.
	Chunked, Plain int64
	// SpoolBytes is what the spool holds: the bytes of uploads
	// received and not yet confirmed by Telegram, as stored (spool.go).
	SpoolBytes int64
}

// Uploads returns what is being uploaded now.
func (s *Store) Uploads(ctx context.Context) (Uploads, error) {
	var u Uploads
	err := s.o.Pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE name IS NOT NULL), count(*) FILTER (WHERE name IS NULL)
		FROM uploads WHERE state = $1`, uploadActive).Scan(&u.Chunked, &u.Plain)
	if err != nil {
		return Uploads{}, fmt.Errorf("count uploads in progress: %w", err)
	}
	u.SpoolBytes = spoolUsage(s.o.SpoolDir)
	return u, nil
}

// spoolUsage returns the bytes in the uploads' spool directories in dir.
// Files come and go while it looks; it counts those it finds.
func spoolUsage(dir string) int64 {
	var n int64
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), spoolPrefix) {
			continue
		}
		filepath.WalkDir(filepath.Join(dir, e.Name()), func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
			return nil
		})
	}
	return n
}
