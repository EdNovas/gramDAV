package content

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/channel"
	"gramdav/internal/tree"
)

// The records of uploads (table uploads, migration 0005) and the sweeper
// that cleans up after them.

// uploadState is the state of an upload's record (uploads.state).
type uploadState string

const (
	// uploadActive: the upload is being received or sent.
	uploadActive uploadState = "active"
	// uploadAborted: it ended without becoming a file; the messages it
	// posted are to be deleted.
	uploadAborted uploadState = "aborted"
	// uploadCommitted: it became a file; the record stays for repeated
	// MOVEs (Options.RepeatedMoveWindow).
	uploadCommitted uploadState = "committed"
)

// abortActiveUploads marks every upload that was in progress aborted: the
// process that ran them is gone, and uploads are never resumed.
func abortActiveUploads(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, "UPDATE uploads SET state = $1 WHERE state = $2", uploadAborted, uploadActive); err != nil {
		return fmt.Errorf("abort the uploads of the last run: %w", err)
	}
	return nil
}

// insertUpload records a new active upload, forgetting a committed one by
// the same name.
func (s *Store) insertUpload(ctx context.Context, key uploadKey) (id int64, err error) {
	err = pgx.BeginFunc(ctx, s.o.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM uploads WHERE credential = $1 AND name = $2 AND state = $3",
			key.credential, key.name, uploadCommitted); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "INSERT INTO uploads (credential, name, state) VALUES ($1, $2, $3) RETURNING id",
			key.credential, key.name, uploadActive).Scan(&id)
	})
	if err != nil {
		return 0, fmt.Errorf("record upload: %w", err)
	}
	return id, nil
}

// insertPut records a plain PUT in progress.
func (s *Store) insertPut(ctx context.Context) (id int64, err error) {
	if err := s.o.Pool.QueryRow(ctx, "INSERT INTO uploads (state) VALUES ($1) RETURNING id", uploadActive).Scan(&id); err != nil {
		return 0, fmt.Errorf("record upload: %w", err)
	}
	return id, nil
}

// setLive records whether the upload id is still handled by its uploader,
// which then cleans up after it itself.
func (s *Store) setLive(id int64, live bool) {
	s.uploadsMu.Lock()
	defer s.uploadsMu.Unlock()
	if live {
		s.live[id] = true
	} else {
		delete(s.live, id)
	}
}

// putCommitted is what the transaction that commits the plain PUT id also
// does: forget the PUT, whose messages are the file's slices from then on.
func putCommitted(id int64) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM uploads WHERE id = $1", id); err != nil {
			return fmt.Errorf("forget the upload: %w", err)
		}
		return nil
	}
}

// dropRecord deletes the record of an upload that never posted anything.
func (s *Store) dropRecord(id int64) {
	if _, err := s.o.Pool.Exec(s.bg, "DELETE FROM uploads WHERE id = $1", id); err != nil {
		s.o.Log.Warn("could not delete an upload's record", "upload_id", id, "err", err)
	}
}

// recordSlice records that the upload id posted slice.
func (s *Store) recordSlice(id int64, slice tree.Slice) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.bg), time.Minute)
	defer cancel()
	for _, loc := range slice.Locations {
		_, err := s.o.Pool.Exec(ctx, "INSERT INTO upload_slices (upload_id, channel_id, message_id) VALUES ($1, $2, $3)",
			id, loc.ChannelID, loc.MessageID)
		if err != nil {
			return fmt.Errorf("record the slice posted: %w", err)
		}
	}
	return nil
}

// commitRecord returns what the transaction that commits upload id as the
// file dst also does: the upload's messages become the file's slices, and
// the upload becomes a committed one, for repeated MOVEs.
func (s *Store) commitRecord(id int64, dst tree.Path) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			WITH forget AS (DELETE FROM upload_slices WHERE upload_id = $1)
			UPDATE uploads SET state = $4, destination = $2, committed_at = $3
			WHERE id = $1 AND state = $5`, id, []string(dst), s.o.Now(), uploadCommitted, uploadActive)
		if err != nil {
			return fmt.Errorf("record the upload committed: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("%w: it was aborted meanwhile", ErrNoUpload)
		}
		return nil
	}
}

// committedBefore returns nil if the upload key was committed as dst within
// Options.RepeatedMoveWindow, and ErrNoUpload otherwise.
func (s *Store) committedBefore(ctx context.Context, key uploadKey, dst tree.Path) error {
	rows, err := s.o.Pool.Query(ctx, `
		SELECT destination FROM uploads
		WHERE credential = $1 AND name = $2 AND state = $4 AND committed_at > $3`,
		key.credential, key.name, s.o.Now().Add(-s.o.RepeatedMoveWindow), uploadCommitted)
	if err != nil {
		return fmt.Errorf("look up committed upload: %w", err)
	}
	destinations, err := pgx.CollectRows(rows, pgx.RowTo[[]string])
	if err != nil {
		return fmt.Errorf("look up committed upload: %w", err)
	}
	for _, d := range destinations {
		if slices.Equal(d, []string(dst)) {
			return nil
		}
	}
	return ErrNoUpload
}

// forgetCommitted deletes the record of the committed upload key and
// reports whether there was one.
func (s *Store) forgetCommitted(ctx context.Context, key uploadKey) (bool, error) {
	tag, err := s.o.Pool.Exec(ctx, "DELETE FROM uploads WHERE credential = $1 AND name = $2 AND state = $3",
		key.credential, key.name, uploadCommitted)
	if err != nil {
		return false, fmt.Errorf("forget committed upload: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// discard removes what upload u, which did not become a file because of
// why, left: its spool directory, then what abort removes.
func (s *Store) discard(u *upload, why error, posted []tree.Slice) {
	if err := os.RemoveAll(u.dir); err != nil {
		s.o.Log.Error("could not remove an upload's spool directory", "dir", u.dir, "err", err)
	}
	s.abort(u.id, why.Error(), posted)
}

// abort removes what the upload id, which did not become a file because of
// why, posted (posted are the slices its uploader knows of) and then its
// records. What cannot be deleted now stays recorded as aborted, for the
// sweeper; once the Store is closing, the upload stays active and the next
// start aborts it.
func (s *Store) abort(id int64, why string, posted []tree.Slice) {
	if s.bg.Err() != nil {
		s.o.Log.Info("upload stopped; its slices are deleted when gramDAV starts again", "upload_id", id, "why", why)
		return
	}
	ctx, cancel := context.WithTimeout(s.bg, time.Minute)
	defer cancel()
	if _, err := s.o.Pool.Exec(ctx, "UPDATE uploads SET state = $2 WHERE id = $1 AND state = $3", id, uploadAborted, uploadActive); err != nil {
		s.o.Log.Error("could not record an upload aborted", "upload_id", id, "err", err)
	}
	var known []tree.Location
	for _, sl := range posted {
		known = append(known, sl.Locations...)
	}
	s.deleteUpload(ctx, id, known, why)
}

// deleteUpload deletes the messages the aborted upload id posted (those
// recorded, and known) unless some content holds them, then the upload's
// records. Flood waits are waited out (schedule.Scheduler.DeleteMessages).
// It logs what fails; the records then stay for the next try.
func (s *Store) deleteUpload(ctx context.Context, id int64, known []tree.Location, why string) {
	err := func() error {
		var (
			channels []int64
			messages []int32
		)
		for _, loc := range known {
			channels = append(channels, loc.ChannelID)
			messages = append(messages, int32(loc.MessageID))
		}
		rows, err := s.o.Pool.Query(ctx, `
			SELECT m.channel_id, m.message_id FROM (
			    SELECT channel_id, message_id FROM upload_slices WHERE upload_id = $1
			  UNION
			    SELECT * FROM unnest($2::bigint[], $3::integer[])
			) m (channel_id, message_id)
			WHERE NOT EXISTS (SELECT 1 FROM slice_locations l WHERE l.channel_id = m.channel_id AND l.message_id = m.message_id)
			ORDER BY 1, 2`, id, channels, messages)
		if err != nil {
			return err
		}
		locs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (tree.Location, error) {
			var loc tree.Location
			err := row.Scan(&loc.ChannelID, &loc.MessageID)
			return loc, err
		})
		if err != nil {
			return err
		}
		if len(locs) > 0 {
			byID, err := channel.ByID(ctx, s.o.Pool)
			if err != nil {
				return err
			}
			for len(locs) > 0 {
				ch := locs[0].ChannelID
				var ids []int
				for len(locs) > 0 && locs[0].ChannelID == ch {
					ids = append(ids, locs[0].MessageID)
					locs = locs[1:]
				}
				c, ok := byID[ch]
				if !ok {
					return fmt.Errorf("no storage channel %d", ch)
				}
				if err := s.o.Schedule.DeleteMessages(ctx, c, ids); err != nil {
					return fmt.Errorf("channel %q: %w", c.Title, err)
				}
			}
		}
		_, err = s.o.Pool.Exec(ctx, "DELETE FROM uploads WHERE id = $1", id)
		return err
	}()
	if err != nil {
		s.o.Log.Error("could not delete the slices of an upload that did not become a file; trying again later",
			"upload_id", id, "why", why, "err", err)
		return
	}
	s.o.Log.Info("deleted an upload that did not become a file", "upload_id", id, "why", why)
}

// sweepInterval is how often the sweeper runs.
func (s *Store) sweepInterval() time.Duration {
	return max(10*time.Millisecond, min(time.Minute, s.o.RepeatedMoveWindow/4, s.o.IdleTimeout/4))
}

// sweep runs until the Store closes. It cancels uploads idle for longer
// than Options.IdleTimeout, forgets committed uploads after
// Options.RepeatedMoveWindow, and deletes the messages of aborted uploads
// that no uploader is cleaning up (those of an earlier run, or whose
// deletion failed).
func (s *Store) sweep() {
	for {
		s.sweepOnce()
		select {
		case <-s.bg.Done():
			return
		case <-time.After(s.sweepInterval()):
		}
	}
}

func (s *Store) sweepOnce() {
	now := s.o.Now()
	s.uploadsMu.Lock()
	for key, u := range s.uploads {
		u.mu.Lock()
		idle := now.Sub(u.lastUse) >= s.o.IdleTimeout
		u.mu.Unlock()
		if idle {
			delete(s.uploads, key)
			u.end(errIdle)
			s.o.Log.Info("cancelled an idle upload", "upload", key.name, "credential", key.credential)
		}
	}
	s.uploadsMu.Unlock()

	ctx := s.bg
	if _, err := s.o.Pool.Exec(ctx, "DELETE FROM uploads WHERE state = $1 AND committed_at <= $2",
		uploadCommitted, now.Add(-s.o.RepeatedMoveWindow)); err != nil && ctx.Err() == nil {
		s.o.Log.Warn("could not forget old committed uploads", "err", err)
	}
	rows, err := s.o.Pool.Query(ctx, "SELECT id FROM uploads WHERE state = $1 ORDER BY id", uploadAborted)
	if err == nil {
		var ids []int64
		ids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		for _, id := range ids {
			s.uploadsMu.Lock()
			live := s.live[id]
			s.uploadsMu.Unlock()
			if !live && ctx.Err() == nil {
				s.deleteUpload(ctx, id, nil, "aborted earlier")
			}
		}
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		s.o.Log.Warn("could not list aborted uploads", "err", err)
	}
}
