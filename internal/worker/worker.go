// Package worker manages Workers: the Telegram user accounts gramDAV moves
// file content with (ADR-0001).
//
// A Worker is logged in once from the command line ([Login]); its session is
// sealed with the master key and stored in PostgreSQL. The serving process
// connects every active Worker ([Open]), refreshes what Telegram says about
// it (DC, Premium, upload limit) periodically ([Manager.Run]), and disables a
// Worker for good when its authorization is lost (session revoked, account
// banned): it is then skipped everywhere, and the storage channels it created
// take no new files.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/config"
	"gramdav/internal/masterkey"
	"gramdav/internal/telegram"
)

// Deps are what this package needs from the rest of gramDAV.
type Deps struct {
	Pool     *pgxpool.Pool
	Key      masterkey.Key
	Telegram telegram.Network
	Config   config.Config
	Log      *slog.Logger
}

// Info is a Worker as stored, for listing.
type Info struct {
	ID     int64
	Name   string
	UserID int64
	Limits
	LimitsCheckedAt time.Time
	// DisabledReason is empty while the Worker is active.
	DisabledReason string
	DisabledAt     time.Time
}

// Active reports whether the Worker is in use.
func (i Info) Active() bool { return i.DisabledReason == "" }

// DisabledStatus says since when and why the Worker is disabled, as in
// "disabled since 2026-12-04T10:00:00Z: session revoked".
func (i Info) DisabledStatus() string {
	return fmt.Sprintf("disabled since %s: %s", i.DisabledAt.UTC().Format(time.RFC3339), i.DisabledReason)
}

// State is what a Worker is in serve.
type State string

// States.
const (
	// Connected: active and connected to Telegram, in use.
	Connected State = "connected"
	// Disconnected: active, but not connected to Telegram; serve tries
	// again at every Worker refresh.
	Disconnected State = "disconnected"
	// Disabled: its Telegram authorization was lost.
	Disabled State = "disabled"
)

// States lists every State.
var States = []State{Connected, Disconnected, Disabled}

// State returns the state of the Worker i describes, whom m connects.
func (m *Manager) State(i Info) State {
	if !i.Active() {
		return Disabled
	}
	m.mu.Lock()
	_, connected := m.workers[i.ID]
	m.mu.Unlock()
	if connected {
		return Connected
	}
	return Disconnected
}

// Limits is what Telegram allows a Worker and what gramDAV makes of it.
type Limits struct {
	DC      int
	Premium bool
	// UploadLimit is the largest file the account may upload, in bytes.
	UploadLimit int64
	// SliceSize is the configured slice size, capped at UploadLimit.
	SliceSize int64
	// ConfiguredSliceSize is the slice size the config file asks for.
	ConfiguredSliceSize int64
}

// SliceCapped reports whether the configured slice size exceeds the
// Worker's upload limit and is replaced by it.
func (l Limits) SliceCapped() bool { return l.ConfiguredSliceSize > l.UploadLimit }

// Fallback upload limits, in parts, when Telegram's client configuration
// does not say: 2000 MiB free, 4000 MiB Premium.
const (
	fallbackMaxPartsFree    = 4000
	fallbackMaxPartsPremium = 8000
)

// limitsOf works out a Worker's limits from what Telegram says about the
// account. fallback is true when Telegram gave no upload limit.
func limitsOf(cfg config.Config, name string, a telegram.Account) (l Limits, fallback bool) {
	parts := a.UploadMaxParts
	if parts <= 0 {
		fallback = true
		parts = fallbackMaxPartsFree
		if a.Premium {
			parts = fallbackMaxPartsPremium
		}
	}
	l = Limits{
		DC:                  a.DC,
		Premium:             a.Premium,
		UploadLimit:         int64(parts) * telegram.PartSize,
		ConfiguredSliceSize: int64(cfg.SliceSize(name)),
	}
	l.SliceSize = min(l.ConfiguredSliceSize, l.UploadLimit)
	return l, fallback
}

var validName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$`)

// ErrInvalidName is returned for a Worker name that is not allowed.
var ErrInvalidName = errors.New("Worker names are 1-64 characters from A-Z, a-z, 0-9, '.', '_' and '-', not starting with '.'")

// ErrNotFound is returned for a Worker name that does not exist.
var ErrNotFound = errors.New("no such Worker")

// Login logs the Telegram account behind p in as the Worker name, and
// stores its session sealed with the master key. Logging in an existing
// Worker again replaces its session and re-enables it; it must be the same
// Telegram account. Nothing is stored if the login fails.
func Login(ctx context.Context, d Deps, name string, p telegram.Prompter) (Info, error) {
	if !validName.MatchString(name) {
		return Info{}, ErrInvalidName
	}
	session := &memorySession{}
	c, err := d.Telegram.Connect(ctx, session, telegram.ConnectOptions{})
	if err != nil {
		return Info{}, fmt.Errorf("connect to Telegram: %w", err)
	}
	defer c.Close()
	if err := c.Login(ctx, p); err != nil {
		return Info{}, fmt.Errorf("log in: %w", err)
	}
	acct, err := c.Self(ctx)
	if err != nil {
		return Info{}, fmt.Errorf("read account: %w", err)
	}
	if acct.Bot {
		return Info{}, errors.New("this is a bot account; Workers must be user accounts (ADR-0001)")
	}
	limits, _ := limitsOf(d.Config, name, acct)
	sealed := d.Key.Seal(session.get(), sessionAAD(name))

	err = pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var userID int64
		err := tx.QueryRow(ctx, "SELECT telegram_user_id FROM workers WHERE name = $1 FOR UPDATE", name).Scan(&userID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			_, err = tx.Exec(ctx, `INSERT INTO workers (name, telegram_user_id, session, dc, premium, upload_limit, limits_checked_at)
				VALUES ($1, $2, $3, $4, $5, $6, now())`,
				name, acct.UserID, sealed, limits.DC, limits.Premium, limits.UploadLimit)
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.ConstraintName == "workers_telegram_user_id_key" {
				var other string
				if err := d.Pool.QueryRow(ctx, "SELECT name FROM workers WHERE telegram_user_id = $1", acct.UserID).Scan(&other); err == nil {
					return fmt.Errorf("this Telegram account is already Worker %q", other)
				}
			}
			return err
		case err != nil:
			return err
		case userID != acct.UserID:
			return fmt.Errorf("Worker %q is Telegram user %d, but this login is user %d; log in the original account, or choose another Worker name", name, userID, acct.UserID)
		}
		_, err = tx.Exec(ctx, `UPDATE workers SET session = $2, dc = $3, premium = $4, upload_limit = $5,
			limits_checked_at = now(), disabled_reason = NULL, disabled_at = NULL WHERE name = $1`,
			name, sealed, limits.DC, limits.Premium, limits.UploadLimit)
		return err
	})
	if err != nil {
		return Info{}, fmt.Errorf("store Worker %s: %w", name, err)
	}
	return get(ctx, d.Pool, d.Config, name)
}

const infoColumns = "id, name, telegram_user_id, dc, premium, upload_limit, limits_checked_at, disabled_reason, disabled_at"

func scanInfo(cfg config.Config, row pgx.Row) (Info, error) {
	var i Info
	var reason *string
	var disabledAt *time.Time
	if err := row.Scan(&i.ID, &i.Name, &i.UserID, &i.DC, &i.Premium, &i.UploadLimit, &i.LimitsCheckedAt, &reason, &disabledAt); err != nil {
		return Info{}, err
	}
	if reason != nil {
		i.DisabledReason, i.DisabledAt = *reason, *disabledAt
	}
	i.ConfiguredSliceSize = int64(cfg.SliceSize(i.Name))
	i.SliceSize = min(i.ConfiguredSliceSize, i.UploadLimit)
	return i, nil
}

// List returns every Worker, active or not, ordered by name.
func List(ctx context.Context, pool *pgxpool.Pool, cfg config.Config) ([]Info, error) {
	rows, err := pool.Query(ctx, "SELECT "+infoColumns+" FROM workers ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("list Workers: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Info, error) { return scanInfo(cfg, row) })
}

func get(ctx context.Context, pool *pgxpool.Pool, cfg config.Config, name string) (Info, error) {
	i, err := scanInfo(cfg, pool.QueryRow(ctx, "SELECT "+infoColumns+" FROM workers WHERE name = $1", name))
	if errors.Is(err, pgx.ErrNoRows) {
		return Info{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return i, err
}

// sessionAAD binds a sealed session to its Worker.
func sessionAAD(name string) []byte { return []byte("worker session " + name) }

// memorySession holds a session during login, so that a failed login stores
// nothing.
type memorySession struct {
	mu   sync.Mutex
	data []byte
}

func (s *memorySession) LoadSession(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data) == 0 {
		return nil, telegram.ErrNoSession
	}
	return append([]byte(nil), s.data...), nil
}

func (s *memorySession) StoreSession(_ context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = append([]byte(nil), data...)
	return nil
}

func (s *memorySession) get() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.data...)
}
