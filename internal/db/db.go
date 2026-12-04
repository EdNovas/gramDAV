// Package db opens gramDAV's PostgreSQL connection pool and migrates the
// schema.
//
// PostgreSQL is the only authority for metadata (ADR-0003).
//
// # Migrations
//
// Migrations are the SQL files in migrations/, embedded in the binary and
// named NNNN_description.sql. [Migrate] applies the pending ones in version
// order, each in its own transaction together with its row in
// schema_migrations, while holding an advisory lock so that two processes
// never migrate at once. A database whose schema is newer than the binary is
// refused. Applied migrations are never edited: a later ticket that changes
// the schema adds the next numbered file.
package db

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Advisory lock keys. Every advisory lock gramDAV takes is listed here so
// that keys never collide.
const (
	// LockMigrate serializes schema migrations.
	LockMigrate int64 = 0x6772616d_00000001
	// LockTree serializes moves and deletes in the directory tree.
	LockTree int64 = 0x6772616d_00000002
	// LockIntegrity is held by the integrity check that is running, so that
	// `gramdav check` and serve's periodic check never run at once.
	LockIntegrity int64 = 0x6772616d_00000009
	// LockWorkers is held by every process connected to the Workers:
	// `gramdav serve`, and the commands that connect them while serve is
	// stopped. A Worker's Telegram session must not be used by two
	// processes at once.
	LockWorkers int64 = 0x6772616d_0000000a
	// LockServe is held by `gramdav serve` while it runs, so that a command
	// knows to hand its work to serve (or to ask the admin to stop it), and
	// a second serve refuses to start.
	LockServe int64 = 0x6772616d_0000000b
)

// Options tune the connection pool.
type Options struct {
	// QueryTracer, if set, observes every statement the pool runs. Tests use
	// it to count statements.
	QueryTracer pgx.QueryTracer
}

// Connect opens a connection pool and checks that the server answers.
func Connect(ctx context.Context, url string, opts Options) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if opts.QueryTracer != nil {
		cfg.ConnConfig.Tracer = opts.QueryTracer
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return pool, nil
}

//go:embed migrations/*.sql
var migrationFiles embed.FS

type migration struct {
	version int
	name    string
	sql     string
}

func migrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return nil, err
	}
	var ms []migration
	for _, e := range entries {
		num, _, ok := strings.Cut(e.Name(), "_")
		v, err := strconv.Atoi(num)
		if !ok || err != nil || !strings.HasSuffix(e.Name(), ".sql") {
			return nil, fmt.Errorf("migration file %s is not named NNNN_description.sql", e.Name())
		}
		sql, err := fs.ReadFile(migrationFiles, "migrations/"+e.Name())
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{version: v, name: strings.TrimSuffix(e.Name(), ".sql"), sql: string(sql)})
	}
	slices.SortFunc(ms, func(a, b migration) int { return a.version - b.version })
	for i := 1; i < len(ms); i++ {
		if ms[i].version == ms[i-1].version {
			return nil, fmt.Errorf("two migrations have version %d", ms[i].version)
		}
	}
	return ms, nil
}

// Migrate applies pending migrations and returns the names of those it
// applied.
func Migrate(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	ms, err := migrations()
	if err != nil {
		return nil, err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", LockMigrate); err != nil {
		return nil, fmt.Errorf("lock for migration: %w", err)
	}
	defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", LockMigrate)

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    integer PRIMARY KEY,
		name       text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return nil, fmt.Errorf("create schema_migrations: %w", err)
	}
	var current int
	if err := conn.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM schema_migrations").Scan(&current); err != nil {
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	if latest := ms[len(ms)-1].version; current > latest {
		return nil, fmt.Errorf("database schema version %d is newer than this gramdav binary supports (%d)", current, latest)
	}

	var applied []string
	for _, m := range ms {
		if m.version <= current {
			continue
		}
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, m.sql); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, name) VALUES ($1, $2)", m.version, m.name)
			return err
		})
		if err != nil {
			return applied, fmt.Errorf("apply migration %s: %w", m.name, err)
		}
		applied = append(applied, m.name)
	}
	return applied, nil
}
