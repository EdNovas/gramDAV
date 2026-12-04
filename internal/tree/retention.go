package tree

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Retained is content in the retention period: retired from the file that
// held it (see retire) and not yet purged.
type Retained struct {
	// ID identifies the content for Restore.
	ID int64
	// Path and ModTime are the file's when the content was retired.
	Path      Path
	ModTime   time.Time
	Size      int64
	DeletedAt time.Time
}

// ErrNotRetained means the content is not in the retention period: it is
// still in the tree, never existed, or is being purged.
var ErrNotRetained = errors.New("no such content in the retention period")

// Retained returns the content in the retention period that was retired
// from under, or from the file under itself, oldest first. The root (an
// empty Path) lists everything.
func (s *Store) Retained(ctx context.Context, under Path) ([]Retained, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, deleted_path, deleted_mtime, size, deleted_at FROM contents
		WHERE deleted_at IS NOT NULL AND NOT purging
		  AND deleted_path[1:cardinality($1::text[])] = $1::text[]
		ORDER BY deleted_at, id`, nonNil(under))
	if err != nil {
		return nil, fmt.Errorf("list retained content: %w", err)
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Retained, error) {
		var r Retained
		var path []string
		err := row.Scan(&r.ID, &path, &r.ModTime, &r.Size, &r.DeletedAt)
		r.Path = path
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("list retained content: %w", err)
	}
	return list, nil
}

// Restore puts the retained content id back into the tree as the file to,
// or at the path it was retired from when to is nil, with the modification
// time the file had then. If a file is there already, Restore fails with
// ErrExists unless overwrite is set; the content that file had is then
// retired in turn. It returns the path restored to.
func (s *Store) Restore(ctx context.Context, id int64, to Path, overwrite bool) (Path, error) {
	err := s.restructure(ctx, func(tx pgx.Tx) error {
		// FOR UPDATE waits for a purge that is marking this content, and
		// then sees it marked.
		var (
			r    Retained
			path []string
		)
		err := tx.QueryRow(ctx, `
			SELECT deleted_path, deleted_mtime, size FROM contents
			WHERE id = $1 AND deleted_at IS NOT NULL AND NOT purging
			FOR UPDATE`, id).Scan(&path, &r.ModTime, &r.Size)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotRetained
		}
		if err != nil {
			return fmt.Errorf("find retained content: %w", err)
		}
		if to == nil {
			to = path
		}
		if len(to) == 0 {
			return ErrIsDir
		}
		lin, err := resolve(ctx, tx, to)
		if err != nil {
			return err
		}
		if lin.found() && !lin.target().IsDir && !overwrite {
			return ErrExists
		}
		if lin, err = mkdirAll(ctx, tx, lin, time.Now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE contents SET deleted_at = NULL, deleted_path = NULL, deleted_mtime = NULL
			WHERE id = $1`, id); err != nil {
			return fmt.Errorf("restore content: %w", err)
		}
		_, err = setContent(ctx, tx, lin, r.ModTime, &id, r.Size)
		return err
	})
	return to, err
}

// mkdirAll creates the directories missing above l's path, with
// modification time mtime, and returns the lineage including them. It fails
// with ErrNoParent when a file is in the way.
func mkdirAll(ctx context.Context, tx pgx.Tx, l lineage, mtime time.Time) (lineage, error) {
	for len(l.nodes) < len(l.path) {
		parent := l.nodes[len(l.nodes)-1]
		if !parent.IsDir {
			return l, ErrNoParent
		}
		n := Node{Name: l.path[len(l.nodes)-1], IsDir: true, ModTime: mtime}
		err := tx.QueryRow(ctx, `
			INSERT INTO nodes (parent_id, name, is_dir, mtime) VALUES ($1, $2, true, $3)
			ON CONFLICT (parent_id, name) DO NOTHING
			RETURNING id`, parent.id, n.Name, mtime).Scan(&n.id)
		if err := insertError(err); err != nil {
			return l, err
		}
		l.nodes = append(l.nodes, n)
	}
	return l, nil
}

// nonNil returns p as a non-nil slice, which pgx sends as an empty array
// rather than NULL.
func nonNil(p Path) []string {
	if p == nil {
		return []string{}
	}
	return p
}
