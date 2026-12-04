// Package credential manages access credentials: the user names and
// passwords WebDAV clients log in with. An access credential can be
// read-only. It has nothing to do with Workers.
//
// gramDAV generates every password itself (192 random bits) and stores only
// its SHA-256 hash. A fast hash is enough for a random secret of that length,
// and it keeps checking HTTP Basic credentials cheap on every request.
// Hashes are stored as "<scheme>$<hex>" so that a slower scheme can be added
// if admin-chosen passwords are ever allowed.
package credential

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Credential is an access credential without its password.
type Credential struct {
	Name      string
	ReadOnly  bool
	CreatedAt time.Time
}

var (
	ErrExists       = errors.New("access credential already exists")
	ErrNotFound     = errors.New("access credential not found")
	ErrInvalidName  = errors.New("access credential names are 1-64 characters from A-Z, a-z, 0-9, '.', '_' and '-', not starting with '.'")
	ErrUnauthorized = errors.New("wrong access credential name or password")
)

var validName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$`)

// Store keeps access credentials in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Add creates an access credential and returns its generated password, which
// is not stored and cannot be shown again.
func (s *Store) Add(ctx context.Context, name string, readOnly bool) (password string, err error) {
	if !validName.MatchString(name) {
		return "", ErrInvalidName
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	password = base64.RawURLEncoding.EncodeToString(b)
	_, err = s.pool.Exec(ctx,
		"INSERT INTO access_credentials (name, password_hash, read_only) VALUES ($1, $2, $3)",
		name, hashPassword(password), readOnly)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return "", fmt.Errorf("%w: %s", ErrExists, name)
	}
	if err != nil {
		return "", fmt.Errorf("add access credential: %w", err)
	}
	return password, nil
}

// List returns all access credentials ordered by name.
func (s *Store) List(ctx context.Context) ([]Credential, error) {
	rows, err := s.pool.Query(ctx, "SELECT name, read_only, created_at FROM access_credentials ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("list access credentials: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Credential, error) {
		var c Credential
		err := row.Scan(&c.Name, &c.ReadOnly, &c.CreatedAt)
		return c, err
	})
}

// Remove deletes an access credential. Requests using it fail from then on.
func (s *Store) Remove(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx, "DELETE FROM access_credentials WHERE name = $1", name)
	if err != nil {
		return fmt.Errorf("remove access credential: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return nil
}

// Authenticate checks a name and password and returns the credential.
func (s *Store) Authenticate(ctx context.Context, name, password string) (Credential, error) {
	var c Credential
	var stored string
	err := s.pool.QueryRow(ctx,
		"SELECT name, read_only, created_at, password_hash FROM access_credentials WHERE name = $1", name,
	).Scan(&c.Name, &c.ReadOnly, &c.CreatedAt, &stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return Credential{}, ErrUnauthorized
	}
	if err != nil {
		return Credential{}, fmt.Errorf("look up access credential: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(stored), []byte(hashPassword(password))) != 1 {
		return Credential{}, ErrUnauthorized
	}
	return c, nil
}

const scheme = "sha256"

func hashPassword(password string) string {
	sum := sha256.Sum256([]byte(password))
	return scheme + "$" + hex.EncodeToString(sum[:])
}

// Access describes the credential's access level for people.
func (c Credential) Access() string {
	if c.ReadOnly {
		return "read-only"
	}
	return "read-write"
}
