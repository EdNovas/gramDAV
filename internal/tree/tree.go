// Package tree is the directory tree: directories and files with their
// metadata, stored only in PostgreSQL (ADR-0003).
//
// Each directory or file is one row in the nodes table pointing at its
// parent, with a unique index on (parent, name). A path is resolved in one
// statement however deep it is, and renaming or moving a directory updates
// one row however much it contains, so the number of statements per operation
// does not depend on the size of the tree.
//
// Moves and deletes run in a transaction holding the db.LockTree advisory
// lock. That keeps two concurrent moves from creating a cycle, and keeps a
// delete from removing something that a concurrent move took out of the
// deleted directory. Creating entries does not take the lock.
package tree

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Path is a path in the tree as its components, root first. The root
// directory is the empty Path. Components are never empty, ".", ".." or
// contain "/"; the caller (the WebDAV layer) guarantees that.
type Path []string

func (p Path) parent() Path { return p[:len(p)-1] }
func (p Path) name() string { return p[len(p)-1] }

// Node is a directory or a file.
type Node struct {
	id      int64
	Name    string // "" for the root
	IsDir   bool
	Size    int64 // bytes; 0 for directories
	ModTime time.Time
}

// Errors returned by Store methods. Wrap-check them with errors.Is.
var (
	ErrNotFound = errors.New("no such file or directory")
	ErrExists   = errors.New("already exists")
	// ErrNoParent means the parent of the path does not exist or is a file.
	ErrNoParent = errors.New("parent directory does not exist")
	ErrIsDir    = errors.New("is a directory")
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

const nodeColumns = "id, name, is_dir, size, mtime"

func scanNode(row pgx.CollectableRow) (Node, error) {
	var n Node
	err := row.Scan(&n.id, &n.Name, &n.IsDir, &n.Size, &n.ModTime)
	return n, err
}

// resolveSQL walks from the root down the components in $1, one index lookup
// per level, and returns every node it reaches.
const resolveSQL = `
WITH RECURSIVE walk (id, name, is_dir, size, mtime, depth) AS (
    SELECT ` + nodeColumns + `, 0 FROM nodes WHERE parent_id IS NULL
  UNION ALL
    SELECT n.id, n.name, n.is_dir, n.size, n.mtime, w.depth + 1
    FROM walk w
    JOIN nodes n ON n.parent_id = w.id AND n.name = ($1::text[])[w.depth + 1]
    WHERE w.depth < cardinality($1::text[])
)
SELECT ` + nodeColumns + ` FROM walk ORDER BY depth`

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
	rows, err := s.pool.Query(ctx, "SELECT "+nodeColumns+" FROM nodes WHERE parent_id = $1 ORDER BY name", n.id)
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
// sets its modification time. created reports whether p is new.
func (s *Store) PutEmptyFile(ctx context.Context, p Path, mtime time.Time) (created bool, err error) {
	if len(p) == 0 {
		return false, ErrIsDir
	}
	l, err := resolve(ctx, s.pool, p)
	if err != nil {
		return false, err
	}
	parent, ok := l.parentDir()
	if !ok {
		return false, ErrNoParent
	}
	if l.found() && l.target().IsDir {
		return false, ErrIsDir
	}
	// The WHERE clause leaves a directory that appeared meanwhile untouched,
	// which then returns no row.
	err = s.pool.QueryRow(ctx, `
		INSERT INTO nodes (parent_id, name, is_dir, size, mtime) VALUES ($1, $2, false, 0, $3)
		ON CONFLICT (parent_id, name) DO UPDATE SET size = 0, mtime = EXCLUDED.mtime
			WHERE NOT nodes.is_dir
		RETURNING xmax = 0`, parent.id, p.name(), mtime).Scan(&created)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrIsDir
	}
	return created, insertError(err)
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
