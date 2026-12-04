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
	"gramdav/internal/schedule"
	"gramdav/internal/worker"
)

// Sources are where the metrics come from: the parts of a running serve.
type Sources struct {
	Pool     *pgxpool.Pool
	Config   config.Config
	Workers  *worker.Manager
	Schedule *schedule.Scheduler
	Log      *slog.Logger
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
	workers, err := src.workers(ctx)
	if err != nil {
		return nil, err
	}
	return workers, nil
}

// workers are the metrics of each Worker.
func (src Sources) workers(ctx context.Context) ([]*family, error) {
	infos, err := worker.List(ctx, src.Pool, src.Config)
	if err != nil {
		return nil, err
	}
	connected := map[int64]bool{}
	for _, w := range src.Workers.Workers() {
		connected[w.ID] = true
	}
	states := src.Schedule.States()
	traffic := src.Workers.Traffic()

	state := gauge("gramdav_worker_state",
		"Whether the Worker is in this state (1) or not (0): connected (in use), disconnected (active, but not connected to Telegram; tried again at every Worker refresh) or disabled (its Telegram authorization was lost; log it in again).")
	today := gauge("gramdav_worker_uploaded_today_bytes",
		"Bytes the Worker uploaded today (a day in worker.daily_cap_timezone) as its daily cap counts them: encryption overhead included, counted when a slice is done.")
	dailyCap := gauge("gramdav_worker_daily_cap_bytes", "The Worker's daily cap (worker.daily_cap).")
	uploaded := counter("gramdav_worker_uploaded_bytes_total",
		"Bytes of upload parts Telegram accepted from the Worker since serve started; its rate is the Worker's upload speed.")
	downloaded := counter("gramdav_worker_downloaded_bytes_total",
		"Bytes Telegram returned to the Worker's block requests since serve started, requests sent again included; its rate is the Worker's download speed.")
	floods := counter("gramdav_worker_flood_waits_total",
		"Flood waits Telegram told the Worker since serve started, by kind: FLOOD_WAIT, or FLOOD_PREMIUM_WAIT (free accounts throttled). Requests in flight at once that all get one count once.")
	floodLeft := gauge("gramdav_worker_flood_wait_seconds",
		"Seconds the Worker must still wait for Telegram (flood wait) and gets no task; 0 when it is not waiting.")
	now := time.Now()
	for _, i := range infos {
		st := states[i.ID]
		floods.add(float64(st.FloodWaits), "worker", i.Name, "kind", "FLOOD_WAIT")
		floods.add(float64(st.PremiumFloodWaits), "worker", i.Name, "kind", "FLOOD_PREMIUM_WAIT")
		floodLeft.add(max(st.FloodedUntil.Sub(now), 0).Seconds(), "worker", i.Name)
	}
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
		today.add(float64(states[i.ID].UploadedToday), "worker", i.Name)
		dailyCap.add(float64(src.Config.DailyCap(i.Name)), "worker", i.Name)
		uploaded.add(float64(traffic[i.ID].Uploaded), "worker", i.Name)
		downloaded.add(float64(traffic[i.ID].Downloaded), "worker", i.Name)
	}
	return []*family{
		gauge("gramdav_workers_connected", "Workers connected to Telegram and in use.").add(float64(len(connected))),
		state, today, dailyCap, uploaded, downloaded, floods, floodLeft,
	}, nil
}
