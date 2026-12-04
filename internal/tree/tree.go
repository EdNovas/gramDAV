// Package tree is the directory tree: directories and files with their
// metadata, stored only in PostgreSQL (ADR-0003).
//
// Each directory or file is one row in the nodes table pointing at its
// parent, with a unique index on (parent, name). A path is resolved in one
// statement however deep it is, and renaming or moving a directory updates
// one row however much it contains, so the number of statements per operation
// does not depend on the size of the tree.
//
// Moves, deletes and writing files run in a transaction holding the
// db.LockTree advisory lock. That keeps two concurrent moves from creating a
// cycle, keeps a delete from removing something that a concurrent move took
// out of the deleted directory, and makes sure that content a file loses is
// always retired (see content.go). Creating directories does not take the
// lock.
//
// A file's content is described by its [Layout]: which slices (storage
// channel messages) hold which bytes. See content.go.
//
// Content a file loses (deleted, overwritten, replaced by a move) is not
// thrown away but retired: it stays restorable for the retention period
// ([Store.Retained], [Store.Restore]) and is then purged
// (gramdav/internal/retention). See retention.go.
package tree

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/db"
)

// Path is a path in the tree as its components, root first. The root
// directory is the empty Path. Components are never empty, ".", ".." or
// contain "/"; the caller (the WebDAV layer) guarantees that.
type Path []string

func (p Path) name() string { return p[len(p)-1] }

// Node is a directory or a file.
type Node struct {
	id      int64
	Name    string // "" for the root
	IsDir   bool
	Size    int64 // bytes; 0 for directories
	ModTime time.Time
	// SHA1 is a file's SHA-1 (20 bytes); nil for directories.
	SHA1 []byte
	// contentID is the file's content (see Layout); 0 for directories and
	// empty files.
	contentID int64
}

// Errors returned by Store methods. Wrap-check them with errors.Is.
var (
	ErrNotFound = errors.New("no such file or directory")
	ErrExists   = errors.New("already exists")
	// ErrNoParent means the parent of the path does not exist or is a file.
	ErrNoParent = errors.New("parent directory does not exist")
	ErrIsDir    = errors.New("is a directory")
	// ErrRoot means the operation cannot apply to the root directory.
	ErrRoot = errors.New("not allowed on the root directory")
	// ErrDestinationExists means a move without overwrite found the
	// destination taken.
	ErrDestinationExists = errors.New("destination already exists")
	// ErrIntoItself means a move's destination is its source, inside its
	// source, or one of its source's ancestors.
	ErrIntoItself = errors.New("cannot move into itself, inside itself, or over its own parent")
)

// Store is the directory tree in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// querier is a pool or a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// lineage is the result of resolving a path: the existing nodes along it,
// from the root down to the deepest one that exists.
type lineage struct {
	nodes []Node
	path  Path
}

// found reports whether the whole path exists.
func (l lineage) found() bool { return len(l.nodes) == len(l.path)+1 }

// target is the node at the path; only valid when found.
func (l lineage) target() Node { return l.nodes[len(l.path)] }

// parentDir returns the directory that holds the path, if it exists.
func (l lineage) parentDir() (Node, bool) {
	if len(l.path) == 0 || len(l.nodes) < len(l.path) {
		return Node{}, false
	}
	p := l.nodes[len(l.path)-1]
	return p, p.IsDir
}

// contains reports whether n is the path's node or one of its ancestors.
func (l lineage) contains(n Node) bool {
	for _, m := range l.nodes {
		if m.id == n.id {
			return true
		}
	}
	return false
}

// nodeColumns are the columns scanNode reads, from nodes n joined with
// withContent.
const (
	nodeColumns = "n.id, n.name, n.is_dir, n.size, n.mtime, n.content_id, c.sha1"
	withContent = "LEFT JOIN contents c ON c.id = n.content_id"
)

// emptySHA1 is the SHA-1 of no bytes: the checksum of every empty file.
var emptySHA1 = sha1.New().Sum(nil)

func scanNode(row pgx.CollectableRow) (Node, error) {
	var n Node
	var contentID *int64
	err := row.Scan(&n.id, &n.Name, &n.IsDir, &n.Size, &n.ModTime, &contentID, &n.SHA1)
	if contentID != nil {
		n.contentID = *contentID
	} else if !n.IsDir {
		n.SHA1 = emptySHA1
	}
	return n, err
}

// resolveSQL walks from the root down the components in $1, one index lookup
// per level, and returns every node it reaches.
const resolveSQL = `
WITH RECURSIVE walk (id, name, is_dir, size, mtime, content_id, depth) AS (
    SELECT id, name, is_dir, size, mtime, content_id, 0 FROM nodes WHERE parent_id IS NULL
  UNION ALL
    SELECT n.id, n.name, n.is_dir, n.size, n.mtime, n.content_id, w.depth + 1
    FROM walk w
    JOIN nodes n ON n.parent_id = w.id AND n.name = ($1::text[])[w.depth + 1]
    WHERE w.depth < cardinality($1::text[])
)
SELECT ` + nodeColumns + ` FROM walk n ` + withContent + ` ORDER BY n.depth`

func resolve(ctx context.Context, q querier, p Path) (lineage, error) {
	components := []string(p)
	if components == nil {
		components = []string{}
	}
	rows, err := q.Query(ctx, resolveSQL, components)
	if err != nil {
		return lineage{}, fmt.Errorf("resolve path: %w", err)
	}
	nodes, err := pgx.CollectRows(rows, scanNode)
	if err != nil {
		return lineage{}, fmt.Errorf("resolve path: %w", err)
	}
	return lineage{nodes: nodes, path: p}, nil
}

// Stat returns the node at p.
func (s *Store) Stat(ctx context.Context, p Path) (Node, error) {
	l, err := resolve(ctx, s.pool, p)
	if err != nil {
		return Node{}, err
	}
	if !l.found() {
		return Node{}, ErrNotFound
	}
	return l.target(), nil
}

// List returns the node at p and, if it is a directory, its children
// ordered by name.
func (s *Store) List(ctx context.Context, p Path) (Node, []Node, error) {
	n, err := s.Stat(ctx, p)
	if err != nil || !n.IsDir {
		return n, nil, err
	}
	rows, err := s.pool.Query(ctx, "SELECT "+nodeColumns+" FROM nodes n "+withContent+" WHERE n.parent_id = $1 ORDER BY n.name", n.id)
	if err != nil {
		return Node{}, nil, fmt.Errorf("list directory: %w", err)
	}
	children, err := pgx.CollectRows(rows, scanNode)
	if err != nil {
		return Node{}, nil, fmt.Errorf("list directory: %w", err)
	}
	return n, children, nil
}

// Mkdir creates the directory p with modification time mtime. Its parent
// must exist.
func (s *Store) Mkdir(ctx context.Context, p Path, mtime time.Time) error {
	if len(p) == 0 {
		return ErrExists
	}
	l, err := resolve(ctx, s.pool, p)
	if err != nil {
		return err
	}
	if l.found() {
		return ErrExists
	}
	parent, ok := l.parentDir()
	if !ok {
		return ErrNoParent
	}
	var id int64
	err = s.pool.QueryRow(ctx, `
		INSERT INTO nodes (parent_id, name, is_dir, mtime) VALUES ($1, $2, true, $3)
		ON CONFLICT (parent_id, name) DO NOTHING
		RETURNING id`, parent.id, p.name(), mtime).Scan(&id)
	return insertError(err)
}

// PutEmptyFile creates the empty file p, or empties the existing file p, and
// sets its modification time. created reports whether p is new. Content p
// had is retired.
func (s *Store) PutEmptyFile(ctx context.Context, p Path, mtime time.Time) (created bool, err error) {
	return s.PutFile(ctx, p, mtime, Layout{})
}

// SetModTime sets the modification time of p.
func (s *Store) SetModTime(ctx context.Context, p Path, mtime time.Time) error {
	n, err := s.Stat(ctx, p)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, "UPDATE nodes SET mtime = $2 WHERE id = $1", n.id, mtime)
	if err != nil {
		return fmt.Errorf("set modification time: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound // deleted meanwhile
	}
	return nil
}

// Move renames and/or moves src to dst. Moving a directory updates one row,
// whatever it contains. If dst exists it is replaced (with everything in it)
// when overwrite is set, and the move fails with ErrDestinationExists
// otherwise. replaced reports whether something was replaced.
func (s *Store) Move(ctx context.Context, src, dst Path, overwrite bool) (replaced bool, err error) {
	if len(src) == 0 || len(dst) == 0 {
		return false, ErrRoot
	}
	err = s.restructure(ctx, func(tx pgx.Tx) error {
		ls, err := resolve(ctx, tx, src)
		if err != nil {
			return err
		}
		if !ls.found() {
			return ErrNotFound
		}
		node := ls.target()
		ld, err := resolve(ctx, tx, dst)
		if err != nil {
			return err
		}
		parent, ok := ld.parentDir()
		if !ok {
			return ErrNoParent
		}
		if ld.contains(node) {
			return ErrIntoItself
		}
		if ld.found() {
			old := ld.target()
			if ls.contains(old) {
				return ErrIntoItself
			}
			if !overwrite {
				return ErrDestinationExists
			}
			if err := deleteSubtree(ctx, tx, ld); err != nil {
				return err
			}
			replaced = true
		}
		_, err = tx.Exec(ctx, "UPDATE nodes SET parent_id = $2, name = $3 WHERE id = $1", node.id, parent.id, dst.name())
		if err != nil {
			return fmt.Errorf("move node: %w", err)
		}
		return nil
	})
	return replaced, err
}

// Usage returns the total size of all files in the tree.
//
// It sums over every file. That is one sequential scan, fast enough for the
// planned million files when only quota requests ask for it; keep a running
// total instead if it ever shows up as slow.
func (s *Store) Usage(ctx context.Context) (int64, error) {
	var used int64
	err := s.pool.QueryRow(ctx, "SELECT coalesce(sum(size), 0)::bigint FROM nodes WHERE NOT is_dir").Scan(&used)
	if err != nil {
		return 0, fmt.Errorf("compute usage: %w", err)
	}
	return used, nil
}

// Delete deletes p and, if it is a directory, everything in it, in one
// statement.
func (s *Store) Delete(ctx context.Context, p Path) error {
	if len(p) == 0 {
		return ErrRoot
	}
	return s.restructure(ctx, func(tx pgx.Tx) error {
		l, err := resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		if !l.found() {
			return ErrNotFound
		}
		return deleteSubtree(ctx, tx, l)
	})
}

// restructure runs f in a transaction holding the tree lock; see the
// package comment.
func (s *Store) restructure(ctx context.Context, f func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", db.LockTree); err != nil {
			return fmt.Errorf("lock tree: %w", err)
		}
		return f(tx)
	})
}

// deleteSubtree deletes the node at l's path and everything under it in one
// statement, and retires the content of the files it deletes.
func deleteSubtree(ctx context.Context, q querier, l lineage) error {
	err := retire(ctx, q, `
		subtree (id, path) AS (
		    SELECT $1::bigint, $2::text[]
		  UNION ALL
		    SELECT c.id, s.path || c.name FROM nodes c JOIN subtree s ON c.parent_id = s.id
		),
		gone AS (DELETE FROM nodes n USING subtree s WHERE n.id = s.id RETURNING n.content_id, s.path, n.mtime)`,
		l.target().id, []string(l.path))
	if err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	return nil
}

// insertError maps the outcome of inserting a node.
func insertError(err error) error {
	var pgErr *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pgx.ErrNoRows):
		return ErrExists // lost a race with another insert
	case errors.As(err, &pgErr) && pgErr.Code == "23503":
		return ErrNoParent // the parent was deleted meanwhile
	}
	return fmt.Errorf("insert node: %w", err)
}
