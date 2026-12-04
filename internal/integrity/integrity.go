// Package integrity finds slices that can no longer be fetched from their
// storage channel, and the damaged files they belong to.
//
// A slice location is lost when its message is gone from the storage
// channel or holds no document; slice_locations.lost_at records when that
// was found. A slice is lost when all its locations are (v1 writes one), and
// a file with a lost slice is a damaged file: reading it fails
// (content.Store.Open), and [Damaged] lists it.
//
// Two things find lost locations: the integrity check ([Checker.Check]),
// which asks Telegram for every slice message in batches of
// telegram.MaxMessagesPerCall, and reads, which report a message they find
// gone through [MarkLost]. The check records what Telegram says, so it also
// unmarks a message that is there after all. It checks the messages of
// retained content too (ticket 08: restoring it must give a whole file), but
// skips content whose purge has begun. Serve runs the check
// periodically ([Checker.Run]); `gramdav check` runs one at once, in serve
// if it runs ([Request], [Checker.Serve]), since only one process may be
// connected to the Workers. An advisory lock (db.LockIntegrity) keeps two
// checks from running together.
package integrity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/channel"
	"gramdav/internal/db"
	"gramdav/internal/schedule"
	"gramdav/internal/telegram"
	"gramdav/internal/tree"
	"gramdav/internal/worker"
)

// Options are what a Checker needs.
type Options struct {
	Pool *pgxpool.Pool
	// Schedule picks the Workers that ask Telegram.
	Schedule *schedule.Scheduler
	// Interval is how often Run checks (config integrity.interval).
	Interval time.Duration
	Log      *slog.Logger
}

// Checker checks that every slice message still exists.
type Checker struct {
	o Options
}

// New returns a Checker.
func New(o Options) *Checker { return &Checker{o: o} }

// maxSleep bounds how long Run sleeps before it looks again when the next
// check is due, so that it notices a first file written meanwhile.
const maxSleep = time.Hour

// Run checks every Interval until ctx ends. The next check is due Interval
// after the last one finished, whether serve or `gramdav check` ran it, so
// restarts do not put it off; before the first check, Interval after the
// oldest content was written.
func (c *Checker) Run(ctx context.Context) {
	retry := min(c.o.Interval, 10*time.Minute)
	for {
		wait, err := c.untilDue(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			c.o.Log.Error("integrity check: find out when the next is due", "err", err)
			wait = retry
		}
		if wait > 0 {
			if sleep(ctx, min(wait, maxSleep)) != nil {
				return
			}
			continue
		}
		r, err := c.Check(ctx)
		if ctx.Err() != nil {
			return
		}
		c.logReport(r, err)
		if err != nil && sleep(ctx, retry) != nil {
			return
		}
	}
}

// untilDue returns how long it is until the next check is due.
func (c *Checker) untilDue(ctx context.Context) (time.Duration, error) {
	var since *time.Time
	err := c.o.Pool.QueryRow(ctx, `SELECT coalesce(
		(SELECT max(finished_at) FROM integrity_checks),
		(SELECT min(created_at) FROM contents))`).Scan(&since)
	if err != nil || since == nil {
		return c.o.Interval, err
	}
	return time.Until(since.Add(c.o.Interval)), nil
}

func (c *Checker) logReport(r Report, err error) {
	switch {
	case errors.Is(err, ErrRunning):
		return
	case r.Finished.IsZero():
		c.o.Log.Error("integrity check failed", "err", err)
		return
	case err != nil:
		c.o.Log.Warn("integrity check incomplete", "checked", r.Checked, "lost", r.Lost, "unchecked", r.Unchecked, "err", err)
	default:
		c.o.Log.Info("integrity check finished", "checked", r.Checked, "lost", r.Lost, "took", r.Finished.Sub(r.Started).Round(time.Second))
	}
	if r.Damaged > 0 {
		c.o.Log.Warn("there are damaged files; `gramdav damaged` lists them", "damaged_files", r.Damaged)
	}
}

// Report says what one check found.
type Report struct {
	Started, Finished time.Time
	// Channels is the number of storage channels that hold slices.
	Channels int
	// Checked is the number of slice messages asked for, and Lost how many
	// of them were gone. Unchecked messages could not be asked for, because
	// no Worker could read their channel.
	Checked, Lost, Unchecked int64
	// Damaged is the number of damaged files after the check.
	Damaged int
}

var (
	// ErrRunning means another integrity check is running.
	ErrRunning = errors.New("an integrity check is already running")
	// ErrNoWorker means no connected Worker is a member of a channel.
	ErrNoWorker = errors.New("no connected Worker is a member of the channel")
)

// Check asks Telegram for every slice message once, marks the gone ones
// lost, and records the check. Messages of channels no Worker could read
// stay unchecked: Check then still records the check, and returns its report
// together with an error naming the channels.
func (c *Checker) Check(ctx context.Context) (Report, error) {
	conn, err := c.o.Pool.Acquire(ctx)
	if err != nil {
		return Report{}, err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", db.LockIntegrity).Scan(&locked); err != nil {
		return Report{}, fmt.Errorf("lock for the integrity check: %w", err)
	}
	if !locked {
		return Report{}, ErrRunning
	}
	defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", db.LockIntegrity)

	channels, err := channel.ByID(ctx, c.o.Pool)
	if err != nil {
		return Report{}, err
	}
	r := Report{Started: time.Now()}
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(channels)) {
		if err := c.checkChannel(ctx, conn.Conn(), channels[id], &r); err != nil {
			if ctx.Err() != nil {
				return r, ctx.Err()
			}
			errs = append(errs, err)
		}
	}
	r.Finished = time.Now()
	_, err = conn.Exec(ctx, `INSERT INTO integrity_checks (started_at, finished_at, checked, lost, unchecked)
		VALUES ($1, $2, $3, $4, $5)`, r.Started, r.Finished, r.Checked, r.Lost, r.Unchecked)
	if err != nil {
		return r, fmt.Errorf("record the integrity check: %w", err)
	}
	if r.Damaged, err = CountDamaged(ctx, c.o.Pool); err != nil {
		return r, err
	}
	return r, errors.Join(errs...)
}

// notPurging restricts a statement on slice_locations to content whose purge
// (ticket 08) has not begun: the purge deletes those messages on purpose.
const notPurging = `NOT EXISTS (SELECT 1 FROM contents c WHERE c.id = slice_locations.content_id AND c.purging)`

// checkChannel checks the slice messages of ch batch by batch, in message
// order, adding to r. Messages of content being purged are skipped.
func (c *Checker) checkChannel(ctx context.Context, conn *pgx.Conn, ch channel.Channel, r *Report) error {
	after := 0
	for first := true; ; first = false {
		rows, err := conn.Query(ctx, `SELECT message_id FROM slice_locations
			WHERE channel_id = $1 AND message_id > $2 AND `+notPurging+`
			ORDER BY message_id LIMIT $3`,
			ch.ID, after, telegram.MaxMessagesPerCall)
		if err != nil {
			return fmt.Errorf("storage channel %q: list slice messages: %w", ch.Title, err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int32])
		if err != nil {
			return fmt.Errorf("storage channel %q: list slice messages: %w", ch.Title, err)
		}
		if len(ids) == 0 {
			return nil
		}
		if first {
			r.Channels++
		}
		found, err := c.getMessages(ctx, ch, ids)
		if err != nil {
			var rest int64
			if err := conn.QueryRow(ctx, "SELECT count(*) FROM slice_locations WHERE channel_id = $1 AND message_id > $2 AND "+notPurging,
				ch.ID, after).Scan(&rest); err == nil {
				r.Unchecked += rest
			}
			return fmt.Errorf("storage channel %q: %w", ch.Title, err)
		}
		// Not nil: pgx would send NULL, and ANY(NULL) never unmarks.
		lost := []int32{}
		for _, id := range ids {
			if !found[int(id)] {
				lost = append(lost, id)
			}
		}
		// Record what Telegram says now: gone messages become lost, and a
		// message marked lost that is there after all is not. A purge that
		// began since the batch was listed (say, during a flood wait) may
		// have deleted some of them: those are left alone.
		_, err = conn.Exec(ctx, `UPDATE slice_locations SET lost_at = CASE WHEN message_id = ANY($2) THEN now() END
			WHERE channel_id = $1 AND message_id = ANY($3) AND (lost_at IS NULL) = (message_id = ANY($2))
			AND `+notPurging,
			ch.ID, lost, ids)
		if err != nil {
			return fmt.Errorf("storage channel %q: record lost slices: %w", ch.Title, err)
		}
		r.Checked += int64(len(ids))
		r.Lost += int64(len(lost))
		after = int(ids[len(ids)-1])
	}
}

// getMessages asks for the messages ids of ch and returns the IDs of those
// that hold a document. It asks the first connected member Worker by name
// that is not flood-waited (the scheduler's pick); when that fails, the
// next one. A flood wait is reported to the scheduler, so the Worker gets
// no other task meanwhile, and waited out in full; then the Worker is asked
// again: the check is in no hurry, and spreading its requests over more
// Workers would only get those flood waits too, which reads would then run
// into.
func (c *Checker) getMessages(ctx context.Context, ch channel.Channel, ids []int32) (map[int]bool, error) {
	want := make([]int, len(ids))
	for i, id := range ids {
		want[i] = int(id)
	}
	tried := map[int64]bool{}
	var errs []error
	for {
		w, tc, err := c.o.Schedule.Member(ctx, ch, func(w *worker.Worker) bool { return tried[w.ID] })
		if errors.Is(err, schedule.ErrNoWorker) {
			if len(errs) == 0 {
				return nil, ErrNoWorker
			}
			return nil, errors.Join(errs...)
		}
		if err != nil {
			return nil, err
		}
		msgs, err := w.Client().GetMessages(ctx, tc, want)
		if f, ok := telegram.AsFloodWait(err); ok {
			c.o.Schedule.FloodWait(w, f)
			c.o.Log.Info("integrity check waits for Telegram", "worker", w.Name, "channel", ch.Title, "wait", f.Duration, "err", err)
			if err := sleep(ctx, f.Duration); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			errs = append(errs, fmt.Errorf("Worker %s: %w", w.Name, err))
			tried[w.ID] = true
			continue
		}
		found := map[int]bool{}
		for _, m := range msgs {
			if m.Document != nil {
				found[m.ID] = true
			}
		}
		return found, nil
	}
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// MarkLost records that the message at loc is gone from its channel, or
// holds no document, as a read found. The next check confirms it, or
// unmarks it if the message is there after all.
func MarkLost(ctx context.Context, pool *pgxpool.Pool, loc tree.Location) error {
	_, err := pool.Exec(ctx, "UPDATE slice_locations SET lost_at = now() WHERE channel_id = $1 AND message_id = $2 AND lost_at IS NULL",
		loc.ChannelID, loc.MessageID)
	if err != nil {
		return fmt.Errorf("mark message %d of storage channel %d lost: %w", loc.MessageID, loc.ChannelID, err)
	}
	return nil
}

// lostSlicesSQL selects the lost slices (content_id, seq): those whose
// locations are all lost.
const lostSlicesSQL = `
	SELECT content_id, seq FROM slice_locations
	WHERE (content_id, seq) IN (SELECT content_id, seq FROM slice_locations WHERE lost_at IS NOT NULL)
	GROUP BY content_id, seq
	HAVING bool_and(lost_at IS NOT NULL)`

// LastCheck returns the newest recorded check: when it finished and how many
// slice messages it could not check. ok is false before the first check.
func LastCheck(ctx context.Context, pool *pgxpool.Pool) (finished time.Time, unchecked int64, ok bool, err error) {
	err = pool.QueryRow(ctx, "SELECT finished_at, unchecked FROM integrity_checks ORDER BY finished_at DESC LIMIT 1").
		Scan(&finished, &unchecked)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, 0, false, nil
	}
	if err != nil {
		return time.Time{}, 0, false, fmt.Errorf("read the last integrity check: %w", err)
	}
	return finished, unchecked, true, nil
}

// CountDamaged returns the number of damaged files in the tree.
func CountDamaged(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `SELECT count(*) FROM nodes WHERE content_id IN (SELECT content_id FROM (`+lostSlicesSQL+`) lost)`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count damaged files: %w", err)
	}
	return n, nil
}

// File is a damaged file.
type File struct {
	// Path is the file's path from the root, such as "/media/film.mkv".
	Path string
	Size int64
	// Slices is the number of slices the file has, and Lost the lost ones
	// by number, counting from 1, in order.
	Slices int
	Lost   []int
	// Channels are the titles of the storage channels the file's slices
	// are in.
	Channels []string
}

// Damaged returns the damaged files in the tree, ordered by path.
func Damaged(ctx context.Context, pool *pgxpool.Pool) ([]File, error) {
	rows, err := pool.Query(ctx, `
		WITH RECURSIVE lost AS (`+lostSlicesSQL+`),
		files AS (
			SELECT n.id, n.parent_id, n.name, n.size, n.content_id, array_agg(lost.seq + 1 ORDER BY lost.seq) AS lost
			FROM lost JOIN nodes n ON n.content_id = lost.content_id
			GROUP BY n.id
		),
		up AS (
			SELECT id AS file_id, parent_id, '/' || name AS path FROM files
			UNION ALL
			SELECT up.file_id, p.parent_id, '/' || p.name || up.path
			FROM up JOIN nodes p ON p.id = up.parent_id
			WHERE p.parent_id IS NOT NULL
		)
		SELECT up.path, f.size,
			(SELECT count(*) FROM slices s WHERE s.content_id = f.content_id),
			f.lost,
			(SELECT array_agg(DISTINCT c.title ORDER BY c.title) FROM slice_locations l
			 JOIN storage_channels c ON c.id = l.channel_id WHERE l.content_id = f.content_id)
		FROM up JOIN files f ON f.id = up.file_id
		WHERE up.parent_id = (SELECT id FROM nodes WHERE parent_id IS NULL)
		ORDER BY up.path COLLATE "C"`)
	if err != nil {
		return nil, fmt.Errorf("list damaged files: %w", err)
	}
	files, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (File, error) {
		var f File
		var lost []int32
		err := row.Scan(&f.Path, &f.Size, &f.Slices, &lost, &f.Channels)
		for _, n := range lost {
			f.Lost = append(f.Lost, int(n))
		}
		return f, err
	})
	if err != nil {
		return nil, fmt.Errorf("list damaged files: %w", err)
	}
	return files, nil
}
