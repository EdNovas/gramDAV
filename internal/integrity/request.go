package integrity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"gramdav/internal/db"
)

// Checks that `gramdav check` asks serve for.
//
// Serve is connected to the Workers, and no second process may use their
// Telegram sessions at once (db.LockWorkers). So while serve runs, `gramdav
// check` does not connect them: [Request] adds a row to check_requests and
// notifies serve, [Checker.Serve] runs the check and records what it found
// in the row, and Request returns that.

// Notification channels.
const (
	requestedChannel = "gramdav_check_requested"
	doneChannel      = "gramdav_check_done"
)

// pollInterval is how often Request looks whether serve still runs while it
// waits.
const pollInterval = time.Second

// ErrServeStopped means serve stopped before the check it was asked for
// ended.
var ErrServeStopped = errors.New("gramdav serve stopped before the check ended; run `gramdav check` again")

// Serve runs the checks [Request] asks for until ctx ends, each at once,
// and waits for them to end. conn is a connection of its own: Serve listens
// on it. Requests that a serve which stopped had taken are ended with
// ErrServeStopped first.
func (c *Checker) Serve(ctx context.Context, conn *pgx.Conn) {
	if _, err := conn.Exec(ctx, "LISTEN "+requestedChannel); err != nil {
		c.o.Log.Error("integrity check requests: listen; `gramdav check` cannot run while serve runs", "err", err)
		return
	}
	if _, err := conn.Exec(ctx, `UPDATE check_requests SET finished_at = now(), error = $1
		WHERE started_at IS NOT NULL AND finished_at IS NULL`, ErrServeStopped.Error()); err != nil {
		c.o.Log.Warn("integrity check requests: end those of an earlier serve", "err", err)
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		for {
			var id int64
			err := conn.QueryRow(ctx, `UPDATE check_requests SET started_at = now()
				WHERE id = (SELECT min(id) FROM check_requests WHERE started_at IS NULL)
				RETURNING id`).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				break
			}
			if err != nil {
				if ctx.Err() == nil {
					c.o.Log.Error("integrity check requests: take one; `gramdav check` cannot run until serve restarts", "err", err)
				}
				return
			}
			wg.Go(func() { c.serveRequest(ctx, id) })
		}
		if _, err := conn.WaitForNotification(ctx); err != nil {
			if ctx.Err() == nil {
				c.o.Log.Error("integrity check requests: wait for one; `gramdav check` cannot run until serve restarts", "err", err)
			}
			return
		}
	}
}

// serveRequest runs the check that request id asks for and records what it
// found.
func (c *Checker) serveRequest(ctx context.Context, id int64) {
	r, err := c.Check(ctx)
	if ctx.Err() != nil {
		err = ErrServeStopped
	} else {
		c.logReport(r, err)
	}
	busy := errors.Is(err, ErrRunning)
	var msg *string
	if err != nil {
		s := err.Error()
		msg = &s
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, err = c.o.Pool.Exec(wctx, `WITH r AS (
			UPDATE check_requests SET finished_at = now(), report = $2, error = $3, busy = $4
			WHERE id = $1 RETURNING id)
		SELECT pg_notify('`+doneChannel+`', id::text) FROM r`, id, r, msg, busy)
	if err != nil {
		c.o.Log.Error("integrity check requests: record the result", "err", err)
	}
}

// Request asks serve, which must be running, to check now, waits for the
// check to end, and returns what [Checker.Check] returned in serve. It fails
// with ErrServeStopped when serve stops first.
func Request(ctx context.Context, url string) (Report, error) {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return Report{}, fmt.Errorf("connect to database: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, "LISTEN "+doneChannel); err != nil {
		return Report{}, err
	}
	var id int64
	if err := conn.QueryRow(ctx, "INSERT INTO check_requests DEFAULT VALUES RETURNING id").Scan(&id); err != nil {
		return Report{}, fmt.Errorf("ask serve to check: %w", err)
	}
	defer conn.Exec(context.WithoutCancel(ctx), "DELETE FROM check_requests WHERE id = $1", id)
	if _, err := conn.Exec(ctx, "SELECT pg_notify($1, $2)", requestedChannel, strconv.FormatInt(id, 10)); err != nil {
		return Report{}, fmt.Errorf("ask serve to check: %w", err)
	}
	for {
		res, err := result(ctx, conn, id)
		if res != nil || err != nil {
			return res.get(err)
		}
		serving, err := db.Held(ctx, conn, db.LockServe)
		if err != nil {
			return Report{}, err
		}
		if !serving {
			// It may have recorded the result just before it stopped.
			if res, err := result(ctx, conn, id); res != nil || err != nil {
				return res.get(err)
			}
			return Report{}, ErrServeStopped
		}
		wctx, cancel := context.WithTimeout(ctx, pollInterval)
		_, err = conn.WaitForNotification(wctx)
		cancel()
		if ctx.Err() != nil {
			return Report{}, ctx.Err()
		}
		if err != nil && !pgconn.Timeout(err) {
			return Report{}, err
		}
	}
}

// outcome is what serve recorded for a request.
type outcome struct {
	report []byte
	err    *string
	busy   bool
}

// result returns what serve recorded for request id, or nil while the check
// runs.
func result(ctx context.Context, conn *pgx.Conn, id int64) (*outcome, error) {
	var (
		o        outcome
		finished bool
	)
	err := conn.QueryRow(ctx, "SELECT finished_at IS NOT NULL, report, error, busy FROM check_requests WHERE id = $1", id).
		Scan(&finished, &o.report, &o.err, &o.busy)
	if err != nil {
		return nil, fmt.Errorf("read the check's result: %w", err)
	}
	if !finished {
		return nil, nil
	}
	return &o, nil
}

// get returns the check's report and error, or err.
func (o *outcome) get(err error) (Report, error) {
	if err != nil {
		return Report{}, err
	}
	if o.busy {
		return Report{}, ErrRunning
	}
	var r Report
	if len(o.report) > 0 {
		if err := json.Unmarshal(o.report, &r); err != nil {
			return Report{}, fmt.Errorf("read the check's report: %w", err)
		}
	}
	if o.err != nil {
		return r, errors.New(*o.err)
	}
	return r, nil
}
