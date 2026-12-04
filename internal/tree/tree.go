// Package tree is the directory tree: directories and files and their
// metadata, stored only in PostgreSQL (ADR-0003).
package tree

import "github.com/jackc/pgx/v5/pgxpool"

// Store is the directory tree in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }
