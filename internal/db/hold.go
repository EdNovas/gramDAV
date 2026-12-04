package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrLocked means another process holds an advisory lock that Hold was to
// take.
var ErrLocked = errors.New("another process holds the lock")

// Hold connects to the database and takes the advisory locks keys on that
// connection, without waiting: it fails with ErrLocked when another process
// holds one of them. The locks last until the connection is closed, also
// when the process dies. The connection is the caller's alone; it may use it
// for anything that does not release the locks.
func Hold(ctx context.Context, url string, keys ...int64) (*pgx.Conn, error) {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	for _, k := range keys {
		var locked bool
		err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", k).Scan(&locked)
		if err == nil && !locked {
			err = ErrLocked
		}
		if err != nil {
			conn.Close(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("take advisory lock %#x: %w", k, err)
		}
	}
	return conn, nil
}

// Querier runs a query that returns one row: a *pgx.Conn or a
// *pgxpool.Pool.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Held reports whether some session holds the advisory lock key in this
// database. It does not take the lock, not even for a moment.
func Held(ctx context.Context, q Querier, key int64) (bool, error) {
	// A lock on one bigint key shows in pg_locks with the high half of the
	// key as classid, the low half as objid and objsubid 1.
	var held bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND objsubid = 1
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid)`, key).Scan(&held)
	if err != nil {
		return false, fmt.Errorf("look for advisory lock %#x: %w", key, err)
	}
	return held, nil
}
