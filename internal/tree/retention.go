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

// Purging is content being purged, with the messages of its slices.
type Purging struct {
	ID       int64
	Messages []Location
}

// StartPurge marks the content retired at or before cutoff as being
// purged: from now on it cannot be restored, and Purging returns it until
// Purged deletes it. It returns how much content it marked.
func (s *Store) StartPurge(ctx context.Context, cutoff time.Time) (int64, error) {
	// A restore that wins the row lock makes deleted_at NULL, and the
	// condition is checked again on the row it leaves.
	tag, err := s.pool.Exec(ctx, `UPDATE contents SET purging = true WHERE deleted_at <= $1 AND NOT purging`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("start purge: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Purging returns up to limit contents being purged whose ID is greater
// than after, in ID order. This includes content whose purge an earlier run
// started and did not finish; some of its messages may be gone already.
func (s *Store) Purging(ctx context.Context, after int64, limit int) ([]Purging, error) {
	rows, err := s.pool.Query(ctx, `
		WITH batch AS (SELECT id FROM contents WHERE purging AND id > $1 ORDER BY id LIMIT $2)
		SELECT b.id, l.channel_id, l.message_id
		FROM batch b LEFT JOIN slice_locations l ON l.content_id = b.id
		ORDER BY b.id, l.seq, l.channel_id`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list content being purged: %w", err)
	}
	defer rows.Close()
	var out []Purging
	for rows.Next() {
		var (
			id        int64
			channelID *int64
			messageID *int
		)
		if err := rows.Scan(&id, &channelID, &messageID); err != nil {
			return nil, fmt.Errorf("list content being purged: %w", err)
		}
		if len(out) == 0 || out[len(out)-1].ID != id {
			out = append(out, Purging{ID: id})
		}
		if channelID != nil {
			p := &out[len(out)-1]
			p.Messages = append(p.Messages, Location{ChannelID: *channelID, MessageID: *messageID})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list content being purged: %w", err)
	}
	return out, nil
}

// Purged deletes the records of the contents ids, which are being purged
// and whose messages are deleted.
func (s *Store) Purged(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, table := range []string{"slice_locations", "slices"} {
			if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE content_id IN
				(SELECT id FROM contents WHERE id = ANY($1) AND purging)`, ids); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM contents WHERE id = ANY($1) AND purging`, ids)
		return err
	})
	if err != nil {
		return fmt.Errorf("delete purged content: %w", err)
	}
	return nil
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
