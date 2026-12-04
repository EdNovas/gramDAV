// Package channel manages storage channels: the private Telegram broadcast
// channels that hold slices.
//
// Every Worker creates PerWorker channels ([Create]), and every Worker is a
// member and admin of every channel ([Sync]). Each Worker keeps its own
// access hash for each channel, because access hashes are per account; use
// [Channel.For] to get the channel as a given Worker sees it. A channel whose
// creator is disabled, or that holds the configured maximum of messages,
// takes no new files ([Channel.Writable]) but stays readable by the other
// Workers.
//
// New files go to the writable channel with the fewest bytes ([Place],
// ADR-0005).
package channel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gramdav/internal/telegram"
	"gramdav/internal/worker"
)

// PerWorker is how many storage channels each Worker creates.
const PerWorker = 2

// Channel is a storage channel.
type Channel struct {
	ID         int64
	TelegramID int64
	Title      string
	CreatorID  int64
	Creator    string
	// CreatorActive is false once the creator is disabled.
	CreatorActive bool
	// Messages is the number of slice messages gramDAV keeps in the
	// channel, and UsedBytes the bytes they hold. Retired content still
	// counts until it is cleaned up.
	Messages  int64
	UsedBytes int64
	// Members are the member Workers' names, ordered.
	Members []string
	// accessHashes maps member Worker IDs to their own access hash.
	accessHashes map[int64]int64
}

// Writable reports whether the channel takes new files: its creator is
// active and it holds fewer than maxMessages messages.
func (c Channel) Writable(maxMessages int64) bool {
	return c.CreatorActive && c.Messages < maxMessages
}

// For returns the channel as the Worker with ID workerID sees it, or false
// if that Worker is not a member.
func (c Channel) For(workerID int64) (telegram.Channel, bool) {
	h, ok := c.accessHashes[workerID]
	return telegram.Channel{ID: c.TelegramID, AccessHash: h}, ok
}

// List returns every storage channel, oldest first, with its usage.
// Counting the usage reads every slice location; use ByID where it is not
// needed.
func List(ctx context.Context, pool *pgxpool.Pool) ([]Channel, error) {
	return list(ctx, pool, `
		SELECT l.channel_id, count(*) AS messages, sum(s.size)::bigint AS bytes
		FROM slice_locations l JOIN slices s ON s.content_id = l.content_id AND s.seq = l.seq
		GROUP BY l.channel_id`)
}

// ByID returns every storage channel by database ID without its usage
// (Messages and UsedBytes are 0): enough to read slices, cheaply.
func ByID(ctx context.Context, pool *pgxpool.Pool) (map[int64]Channel, error) {
	channels, err := list(ctx, pool, `SELECT 0::bigint AS channel_id, 0::bigint AS messages, 0::bigint AS bytes WHERE false`)
	if err != nil {
		return nil, err
	}
	byID := map[int64]Channel{}
	for _, c := range channels {
		byID[c.ID] = c
	}
	return byID, nil
}

// list lists the channels with the usage that usageSQL counts.
func list(ctx context.Context, pool *pgxpool.Pool, usageSQL string) ([]Channel, error) {
	rows, err := pool.Query(ctx, `
		SELECT c.id, c.telegram_id, c.title, c.creator_id, w.name, w.disabled_reason IS NULL,
		       coalesce(u.messages, 0), coalesce(u.bytes, 0),
		       coalesce(array_agg(m.worker_id ORDER BY mw.name) FILTER (WHERE m.worker_id IS NOT NULL), '{}'),
		       coalesce(array_agg(m.access_hash ORDER BY mw.name) FILTER (WHERE m.worker_id IS NOT NULL), '{}'),
		       coalesce(array_agg(mw.name ORDER BY mw.name) FILTER (WHERE m.worker_id IS NOT NULL), '{}')
		FROM storage_channels c
		JOIN workers w ON w.id = c.creator_id
		LEFT JOIN (`+usageSQL+`) u ON u.channel_id = c.id
		LEFT JOIN channel_members m ON m.channel_id = c.id
		LEFT JOIN workers mw ON mw.id = m.worker_id
		GROUP BY c.id, w.name, w.disabled_reason, u.messages, u.bytes
		ORDER BY c.id`)
	if err != nil {
		return nil, fmt.Errorf("list storage channels: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Channel, error) {
		var c Channel
		var ids, hashes []int64
		if err := row.Scan(&c.ID, &c.TelegramID, &c.Title, &c.CreatorID, &c.Creator, &c.CreatorActive,
			&c.Messages, &c.UsedBytes, &ids, &hashes, &c.Members); err != nil {
			return Channel{}, err
		}
		c.accessHashes = map[int64]int64{}
		for i, id := range ids {
			c.accessHashes[id] = hashes[i]
		}
		return c, nil
	})
}

// Create creates storage channels until every Worker in workers has created
// PerWorker of them, then runs Sync. It returns the channels it created.
func Create(ctx context.Context, pool *pgxpool.Pool, workers []*worker.Worker, log *slog.Logger) ([]Channel, error) {
	existing, err := List(ctx, pool)
	if err != nil {
		return nil, err
	}
	have := map[int64]int{}
	for _, c := range existing {
		have[c.CreatorID]++
	}
	var created []Channel
	var errs []error
	for _, w := range workers {
		for range PerWorker - have[w.ID] {
			c, err := create(ctx, pool, w)
			if err != nil {
				errs = append(errs, fmt.Errorf("Worker %s: create storage channel: %w", w.Name, err))
				break
			}
			log.Info("created storage channel", "title", c.Title, "telegram_id", c.TelegramID, "worker", w.Name)
			created = append(created, c)
		}
	}
	if err := Sync(ctx, pool, workers, log); err != nil {
		errs = append(errs, err)
	}
	return created, errors.Join(errs...)
}

func create(ctx context.Context, pool *pgxpool.Pool, w *worker.Worker) (Channel, error) {
	b := make([]byte, 3)
	rand.Read(b)
	title := "gramDAV storage " + hex.EncodeToString(b)
	tc, err := w.Client().CreateChannel(ctx, title)
	if err != nil {
		return Channel{}, err
	}
	c := Channel{TelegramID: tc.ID, Title: title, CreatorID: w.ID, Creator: w.Name, CreatorActive: true,
		Members: []string{w.Name}, accessHashes: map[int64]int64{w.ID: tc.AccessHash}}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, "INSERT INTO storage_channels (telegram_id, title, creator_id) VALUES ($1, $2, $3) RETURNING id",
			tc.ID, title, w.ID).Scan(&c.ID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO channel_members (channel_id, worker_id, access_hash) VALUES ($1, $2, $3)", c.ID, w.ID, tc.AccessHash)
		return err
	})
	if err != nil {
		return Channel{}, fmt.Errorf("record channel %q (Telegram ID %d), which exists in Telegram now: %w", title, tc.ID, err)
	}
	return c, nil
}

// Sync makes every Worker in workers a member and admin of every storage
// channel: a missing member joins through an invite link from a Worker that
// already is one, and the channel's creator promotes it. It records each
// Worker's own access hash. It does what it can and returns every problem.
func Sync(ctx context.Context, pool *pgxpool.Pool, workers []*worker.Worker, log *slog.Logger) error {
	channels, err := List(ctx, pool)
	if err != nil {
		return err
	}
	byID := map[int64]*worker.Worker{}
	for _, w := range workers {
		byID[w.ID] = w
	}
	var errs []error
	for _, c := range channels {
		for _, w := range workers {
			if _, member := c.For(w.ID); !member {
				if err := join(ctx, pool, &c, w, workers); err != nil {
					errs = append(errs, fmt.Errorf("Worker %s: join storage channel %q: %w", w.Name, c.Title, err))
					continue
				}
				log.Info("Worker joined storage channel", "worker", w.Name, "channel", c.Title)
			}
			if w.ID == c.CreatorID {
				continue
			}
			creator := byID[c.CreatorID]
			if creator == nil {
				errs = append(errs, fmt.Errorf("Worker %s: cannot become admin of storage channel %q: only its creator %s can promote it, and %s is not active",
					w.Name, c.Title, c.Creator, c.Creator))
				continue
			}
			tc, _ := c.For(creator.ID)
			if err := creator.Client().PromoteAdmin(ctx, tc, w.UserID); err != nil {
				errs = append(errs, fmt.Errorf("Worker %s: become admin of storage channel %q: %w", w.Name, c.Title, err))
			}
		}
	}
	return errors.Join(errs...)
}

// join adds w to c with an invite link from a member of c, preferring the
// creator, and records w's access hash.
func join(ctx context.Context, pool *pgxpool.Pool, c *Channel, w *worker.Worker, workers []*worker.Worker) error {
	var inviter *worker.Worker
	for _, x := range workers {
		if _, ok := c.For(x.ID); ok && (inviter == nil || x.ID == c.CreatorID) {
			inviter = x
		}
	}
	if inviter == nil {
		return errors.New("no active Worker is a member that could invite it")
	}
	tc, _ := c.For(inviter.ID)
	link, err := inviter.Client().ExportInvite(ctx, tc)
	if err != nil {
		return fmt.Errorf("get an invite link from %s: %w", inviter.Name, err)
	}
	joined, err := w.Client().JoinChannel(ctx, link)
	if err != nil {
		return err
	}
	if joined.ID != c.TelegramID {
		return fmt.Errorf("the invite link led to channel %d, not %d", joined.ID, c.TelegramID)
	}
	_, err = pool.Exec(ctx, `INSERT INTO channel_members (channel_id, worker_id, access_hash) VALUES ($1, $2, $3)
		ON CONFLICT (channel_id, worker_id) DO UPDATE SET access_hash = excluded.access_hash`, c.ID, w.ID, joined.AccessHash)
	if err != nil {
		return fmt.Errorf("record membership: %w", err)
	}
	c.accessHashes[w.ID] = joined.AccessHash
	return nil
}

// ErrNoneWritable means no storage channel takes new files.
var ErrNoneWritable = errors.New("no storage channel takes new files (each is full or its creator is disabled); " +
	"log in another Worker and run `gramdav channel create`")

// Place chooses the storage channel for a new file (ADR-0005): of the
// writable channels for which usable returns true, the one holding the
// fewest bytes, the oldest on a tie.
func Place(ctx context.Context, pool *pgxpool.Pool, maxMessages int64, usable func(Channel) bool) (Channel, error) {
	channels, err := List(ctx, pool)
	if err != nil {
		return Channel{}, err
	}
	var best *Channel
	for i, c := range channels {
		if c.Writable(maxMessages) && usable(c) && (best == nil || c.UsedBytes < best.UsedBytes) {
			best = &channels[i]
		}
	}
	if best == nil {
		return Channel{}, ErrNoneWritable
	}
	return *best, nil
}
