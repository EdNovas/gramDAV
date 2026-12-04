// Package metrics serves gramDAV's metrics at /metrics in the Prometheus
// text format. Every metric is computed when it is scraped, from the
// database and from what the running parts of gramDAV know; docs/metrics.md
// lists them all.
package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/config"
	"gramdav/internal/worker"
)

// Sources are where the metrics come from: the parts of a running serve.
type Sources struct {
	Pool    *pgxpool.Pool
	Config  config.Config
	Workers *worker.Manager
	Log     *slog.Logger
}

// Handler serves the metrics.
func Handler(src Sources) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		families, err := src.collect(ctx)
		if err != nil {
			src.Log.Warn("metrics: database unavailable", "err", err)
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", ContentType)
		write(w, families)
	})
}

// collect computes every metric.
func (src Sources) collect(ctx context.Context) ([]*family, error) {
	infos, err := worker.List(ctx, src.Pool, src.Config)
	if err != nil {
		return nil, err
	}
	connected := map[int64]bool{}
	for _, w := range src.Workers.Workers() {
		connected[w.ID] = true
	}
	state := gauge("gramdav_worker_state",
		"Whether the Worker is in this state (1) or not (0): connected (in use), disconnected (active, but not connected to Telegram; retried every 10 minutes) or disabled (its authorization was lost; log it in again).")
	for _, i := range infos {
		now := "disabled"
		switch {
		case !i.Active():
		case connected[i.ID]:
			now = "connected"
		default:
			now = "disconnected"
		}
		for _, s := range []string{"connected", "disconnected", "disabled"} {
			state.add(boolValue(s == now), "worker", i.Name, "state", s)
		}
	}
	return []*family{
		gauge("gramdav_workers_connected", "Workers connected to Telegram and in use.").add(float64(len(connected))),
		state,
	}, nil
}
