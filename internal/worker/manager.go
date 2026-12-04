package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"gramdav/internal/telegram"
)

// Manager keeps every active Worker connected. Later parts of gramDAV get
// their Workers from [Manager.Workers].
type Manager struct {
	d Deps

	mu      sync.Mutex
	workers map[int64]*Worker // active and connected, by ID
	traffic map[int64]*trafficCounters
	closed  bool
}

// Worker is an active, connected Worker.
type Worker struct {
	ID     int64
	Name   string
	UserID int64

	m *Manager

	mu     sync.Mutex
	client telegram.Client
	limits Limits
	// checked is set once limits come from Telegram rather than the
	// database.
	checked bool
	lost    bool
}

// Client is the Worker's Telegram connection. When a call reveals that the
// Worker's authorization is lost, the Worker is disabled before the call
// returns *telegram.AuthLostError.
func (w *Worker) Client() telegram.Client {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.client
}

// Limits returns what Telegram allowed the Worker at the last refresh.
func (w *Worker) Limits() Limits {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.limits
}

// Open checks that every active Worker's session can be decrypted with the
// master key, then connects the Workers and refreshes their limits. An
// undecryptable session is an error (the master key file is probably the
// wrong one); a Worker that cannot connect is logged and tried again at the
// next refresh; a Worker whose authorization is lost is disabled.
func Open(ctx context.Context, d Deps) (*Manager, error) {
	infos, err := List(ctx, d.Pool, d.Config)
	if err != nil {
		return nil, err
	}
	for _, i := range infos {
		if !i.Active() {
			continue
		}
		if _, err := (&dbSession{d: d, id: i.ID, name: i.Name}).LoadSession(ctx); err != nil && !errors.Is(err, telegram.ErrNoSession) {
			return nil, err
		}
	}
	m := &Manager{d: d, workers: map[int64]*Worker{}, traffic: map[int64]*trafficCounters{}}
	m.Refresh(ctx)
	return m, nil
}

// Workers returns the active, connected Workers ordered by name.
func (m *Manager) Workers() []*Worker {
	m.mu.Lock()
	defer m.mu.Unlock()
	ws := make([]*Worker, 0, len(m.workers))
	for _, w := range m.workers {
		ws = append(ws, w)
	}
	slices.SortFunc(ws, func(a, b *Worker) int { return strings.Compare(a.Name, b.Name) })
	return ws
}

// Run refreshes the Workers every interval until ctx ends.
func (m *Manager) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.Refresh(ctx)
		}
	}
}

// Refresh brings the set of connected Workers in line with the database
// (connecting Workers logged in since, dropping Workers disabled since) and
// reads every Worker's DC, Premium status and upload limit from Telegram.
// Problems are logged.
func (m *Manager) Refresh(ctx context.Context) {
	infos, err := List(ctx, m.d.Pool, m.d.Config)
	if err != nil {
		m.d.Log.Error("refresh Workers", "err", err)
		return
	}
	active := map[int64]Info{}
	for _, i := range infos {
		if i.Active() {
			active[i.ID] = i
		}
	}
	m.mu.Lock()
	var gone []*Worker
	for id, w := range m.workers {
		if _, ok := active[id]; !ok {
			gone = append(gone, w)
			delete(m.workers, id)
		}
	}
	var toConnect []Info
	for id, i := range active {
		if _, ok := m.workers[id]; !ok {
			toConnect = append(toConnect, i)
		}
	}
	m.mu.Unlock()
	for _, w := range gone {
		w.close()
	}

	var wg sync.WaitGroup
	for _, i := range toConnect {
		wg.Go(func() { m.connect(ctx, i) })
	}
	wg.Wait()
	for _, w := range m.Workers() {
		wg.Go(func() { m.refreshLimits(ctx, w) })
	}
	wg.Wait()
}

func (m *Manager) connect(ctx context.Context, i Info) {
	w := &Worker{ID: i.ID, Name: i.Name, UserID: i.UserID, m: m, limits: i.Limits}
	c, err := m.d.Telegram.Connect(ctx, &dbSession{d: m.d, id: i.ID, name: i.Name}, telegram.ConnectOptions{
		OnAuthLost:          func(e *telegram.AuthLostError) { m.disable(w, e) },
		DownloadConnections: m.d.Config.DownloadConnections(i.Name),
	})
	if err != nil {
		m.d.Log.Error("connect Worker", "worker", i.Name, "err", err)
		return
	}
	w.mu.Lock()
	w.client = countingClient{Client: c, c: m.trafficOf(w.ID)}
	lost := w.lost
	w.mu.Unlock()
	m.mu.Lock()
	if lost || m.closed {
		m.mu.Unlock()
		c.Close()
		return
	}
	m.workers[w.ID] = w
	m.mu.Unlock()
	m.d.Log.Info("connected Worker", "worker", w.Name)
}

func (m *Manager) refreshLimits(ctx context.Context, w *Worker) {
	acct, err := w.Client().Self(ctx)
	if err != nil {
		if _, lost := telegram.AsAuthLost(err); !lost {
			m.d.Log.Warn("refresh Worker limits", "worker", w.Name, "err", err)
		}
		return
	}
	l, fallback := limitsOf(m.d.Config, w.Name, acct)
	if fallback {
		m.d.Log.Warn("Telegram did not report an upload limit; assuming the usual one", "worker", w.Name, "limit_bytes", l.UploadLimit)
	}
	w.mu.Lock()
	old, first := w.limits, !w.checked
	w.limits, w.checked = l, true
	w.mu.Unlock()
	changed := first || old.Premium != l.Premium || old.UploadLimit != l.UploadLimit
	if changed {
		m.d.Log.Info("Worker limits", "worker", w.Name, "dc", l.DC, "premium", l.Premium,
			"upload_limit_bytes", l.UploadLimit, "slice_size_bytes", l.SliceSize)
	}
	if changed && l.SliceCapped() {
		m.d.Log.Warn("configured slice size exceeds the Worker's upload limit; using the limit",
			"worker", w.Name, "slice_size_bytes", l.ConfiguredSliceSize, "upload_limit_bytes", l.UploadLimit)
	}
	_, err = m.d.Pool.Exec(ctx, `UPDATE workers SET dc = $2, premium = $3, upload_limit = $4, limits_checked_at = now()
		WHERE id = $1`, w.ID, l.DC, l.Premium, l.UploadLimit)
	if err != nil {
		m.d.Log.Error("store Worker limits", "worker", w.Name, "err", err)
	}
}

// disable stops using w for good because its authorization is lost.
func (m *Manager) disable(w *Worker, e *telegram.AuthLostError) {
	w.mu.Lock()
	already := w.lost
	w.lost = true
	c := w.client
	w.mu.Unlock()
	if already {
		return
	}
	m.mu.Lock()
	if m.workers[w.ID] == w {
		delete(m.workers, w.ID)
	}
	m.mu.Unlock()
	m.d.Log.Error("Worker disabled: its Telegram authorization is lost; log it in again with `gramdav worker login` if the account still exists",
		"worker", w.Name, "reason", e.Description())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := m.d.Pool.Exec(ctx, `UPDATE workers SET disabled_reason = $2, disabled_at = now()
		WHERE id = $1 AND disabled_reason IS NULL`, w.ID, e.Description()); err != nil {
		m.d.Log.Error("store disabled Worker", "worker", w.Name, "err", err)
	}
	if c != nil {
		go c.Close()
	}
}

func (w *Worker) close() {
	if c := w.Client(); c != nil {
		c.Close()
	}
}

// Close disconnects every Worker.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	ws := m.workers
	m.workers = map[int64]*Worker{}
	m.mu.Unlock()
	for _, w := range ws {
		w.close()
	}
}

// dbSession is a Worker's session in the workers table, sealed with the
// master key.
type dbSession struct {
	d    Deps
	id   int64
	name string
}

func (s *dbSession) LoadSession(ctx context.Context) ([]byte, error) {
	var sealed []byte
	err := s.d.Pool.QueryRow(ctx, "SELECT session FROM workers WHERE id = $1", s.id).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && sealed == nil) {
		return nil, telegram.ErrNoSession
	}
	if err != nil {
		return nil, fmt.Errorf("load session of Worker %s: %w", s.name, err)
	}
	data, err := s.d.Key.Open(sealed, sessionAAD(s.name))
	if err != nil {
		return nil, fmt.Errorf("session of Worker %s: %w", s.name, err)
	}
	return data, nil
}

func (s *dbSession) StoreSession(ctx context.Context, data []byte) error {
	var sealed []byte
	if len(data) > 0 {
		sealed = s.d.Key.Seal(data, sessionAAD(s.name))
	}
	if _, err := s.d.Pool.Exec(ctx, "UPDATE workers SET session = $2 WHERE id = $1", s.id, sealed); err != nil {
		return fmt.Errorf("store session of Worker %s: %w", s.name, err)
	}
	return nil
}
