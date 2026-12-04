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

	"gramdav/internal/backup"
	"gramdav/internal/channel"
	"gramdav/internal/config"
	"gramdav/internal/content"
	"gramdav/internal/integrity"
	"gramdav/internal/schedule"
	"gramdav/internal/worker"
)

// Sources are where the metrics come from: the parts of a running serve.
type Sources struct {
	Pool     *pgxpool.Pool
	Config   config.Config
	Workers  *worker.Manager
	Schedule *schedule.Scheduler
	Content  *content.Store
	// Reads is fed by content.Options.OnBlockRead.
	Reads   *Reads
	Backups *backup.Scheduler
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
	var all []*family
	for _, group := range []func(context.Context) ([]*family, error){src.workers, src.uploads, src.channels, src.integrity, src.backups} {
		fs, err := group(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, fs...)
	}
	return append(all, src.Reads.families()...), nil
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
	uploading := gauge("gramdav_worker_uploading_slices",
		"Slices the Worker is uploading now (at most worker.concurrent_uploads).")
	reading := gauge("gramdav_worker_read_streams",
		"Read streams (GETs) the Worker serves now (at most worker.read_streams).")
	now := time.Now()
	for _, i := range infos {
		st := states[i.ID]
		uploading.add(float64(st.Uploading), "worker", i.Name)
		reading.add(float64(st.Reading), "worker", i.Name)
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
		state, today, dailyCap, uploaded, downloaded, floods, floodLeft, uploading, reading,
	}, nil
}

// integrity are the metrics of damaged files and integrity checks.
func (src Sources) integrity(ctx context.Context) ([]*family, error) {
	damaged, err := integrity.CountDamaged(ctx, src.Pool)
	if err != nil {
		return nil, err
	}
	finished, unchecked, _, err := integrity.LastCheck(ctx, src.Pool)
	if err != nil {
		return nil, err
	}
	return []*family{
		gauge("gramdav_damaged_files",
			"Damaged files: files with a slice no storage channel holds any more (`gramdav damaged` lists them).").
			add(float64(damaged)),
		gauge("gramdav_integrity_last_check_timestamp_seconds",
			"When the last integrity check finished, as a Unix time; 0 before the first (serve checks every integrity.interval).").
			add(unixTime(finished)),
		gauge("gramdav_integrity_last_check_unchecked_messages",
			"Slice messages the last integrity check could not check because no Worker could read their storage channel.").
			add(float64(unchecked)),
	}, nil
}

// channels are the metrics of each storage channel.
func (src Sources) channels(ctx context.Context) ([]*family, error) {
	channels, err := channel.List(ctx, src.Pool)
	if err != nil {
		return nil, err
	}
	messages := gauge("gramdav_channel_messages",
		"Slice messages gramDAV keeps in the storage channel, content in its retention period included; it takes no new files from channels.max_messages on.")
	used := gauge("gramdav_channel_used_bytes",
		"File bytes the storage channel's slice messages hold (without encryption overhead), content in its retention period included.")
	writable := gauge("gramdav_channel_writable",
		"Whether the storage channel takes new files (1): its creator is active and it holds fewer than channels.max_messages messages.")
	for _, c := range channels {
		messages.add(float64(c.Messages), "channel", c.Title)
		used.add(float64(c.UsedBytes), "channel", c.Title)
		writable.add(boolValue(c.Writable(src.Config.Channels.MaxMessages)), "channel", c.Title)
	}
	return []*family{messages, used, writable}, nil
}

// backups are the metrics of metadata backups.
func (src Sources) backups(context.Context) ([]*family, error) {
	st := src.Backups.Status()
	return []*family{
		gauge("gramdav_backup_enabled", "Whether serve backs the database up (1) or backups are turned off with backup.enabled = false (0).").
			add(boolValue(!st.Off)),
		gauge("gramdav_backup_failing", "Whether the last backup attempt failed (1) or not (0); serve tries again one backup.interval later.").
			add(boolValue(st.Failing())),
		gauge("gramdav_backup_last_success_timestamp_seconds",
			"When the newest backup in backup.dir was started, as a Unix time; 0 if there is none.").
			add(unixTime(st.LastSuccess)),
		gauge("gramdav_backup_last_failure_timestamp_seconds",
			"When the last failed backup attempt failed, as a Unix time; 0 if none failed since serve started.").
			add(unixTime(st.LastFailure)),
		gauge("gramdav_backup_next_timestamp_seconds", "When the next backup is due, as a Unix time; 0 when backups are off.").
			add(unixTime(st.Next)),
	}, nil
}

// unixTime is t in seconds since 1970, or 0 for the zero time.
func unixTime(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixNano()) / 1e9
}

// uploads are the metrics of uploads in progress.
func (src Sources) uploads(ctx context.Context) ([]*family, error) {
	u, err := src.Content.Uploads(ctx)
	if err != nil {
		return nil, err
	}
	return []*family{
		gauge("gramdav_uploads_in_progress",
			"Uploads in progress: chunked (large files, rclone's nextcloud chunked upload) and plain (PUTs of small files).").
			add(float64(u.Chunked), "kind", "chunked").
			add(float64(u.Plain), "kind", "plain"),
		gauge("gramdav_spool_bytes",
			"Bytes in the spool (upload.spool_dir): what uploads received and Telegram has not confirmed yet, as stored (encrypted segments when encryption is on).").
			add(float64(u.SpoolBytes)),
	}, nil
}
