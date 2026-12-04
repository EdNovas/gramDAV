package tree

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"gramdav/internal/encryption"
)

// Format says how a content's slices hold the file's bytes. Every content
// records its format, so new formats never break reading old files.
type Format int16

const (
	// FormatPlain stores the file's bytes as they are: slice i is the
	// bytes [Slices[i].Offset, Slices[i].Offset+Slices[i].Size) of the
	// file.
	FormatPlain Format = 1
	// FormatEncrypted stores the file's bytes encrypted with the file key
	// Layout.FileKey, in segments of encryption.SegmentSize bytes, as
	// package encryption describes. Every slice starts on a segment
	// boundary; Offset and Size still count the file's bytes.
	FormatEncrypted Format = 2
)

// Layout is how one file's content is stored. Empty files have the zero
// Layout: no slices, nothing in Telegram.
type Layout struct {
	Format Format
	// FileKey is the file key sealed with the master key, for
	// FormatEncrypted; nil for FormatPlain. The tree stores it as is.
	FileKey []byte
	// Size and SHA1 describe the file's bytes.
	Size int64
	SHA1 []byte
	// Slices are in file order and cover the file without gaps.
	Slices []Slice
}

// Slice is a consecutive piece of a file, stored as one document message.
type Slice struct {
	// Offset and Size are the bytes of the file the slice holds, before
	// any encryption.
	Offset int64
	Size   int64
	// Locations are the messages holding the slice. v1 writes one.
	Locations []Location
}

// Location is a message in a storage channel.
type Location struct {
	// ChannelID is the storage channel's database ID (channel.Channel.ID).
	ChannelID int64
	MessageID int
	// Lost is set (by Layout) when the message was found gone from its
	// channel; see package integrity. Writing ignores it.
	Lost bool
}

// Messages returns every location of every slice of l.
func (l Layout) Messages() []Location {
	var out []Location
	for _, s := range l.Slices {
		out = append(out, s.Locations...)
	}
	return out
}

func (l Layout) check() error {
	if (l.Size == 0) != (len(l.Slices) == 0) {
		return fmt.Errorf("layout of %d bytes has %d slices", l.Size, len(l.Slices))
	}
	if l.Size == 0 {
		return nil
	}
	if len(l.SHA1) != 20 {
		return errors.New("layout without SHA-1")
	}
	switch l.Format {
	case FormatPlain:
		if l.FileKey != nil {
			return errors.New("unencrypted layout with a file key")
		}
	case FormatEncrypted:
		if len(l.FileKey) == 0 {
			return errors.New("encrypted layout without a file key")
		}
	default:
		return fmt.Errorf("layout of unknown format %d", l.Format)
	}
	var next int64
	for i, s := range l.Slices {
		if s.Offset != next || s.Size <= 0 || len(s.Locations) == 0 {
			return fmt.Errorf("slice %d of layout: offset %d, size %d, %d locations", i, s.Offset, s.Size, len(s.Locations))
		}
		if l.Format == FormatEncrypted && s.Offset%encryption.SegmentSize != 0 {
			return fmt.Errorf("slice %d of encrypted layout starts at %d, not on a segment boundary", i, s.Offset)
		}
		next += s.Size
	}
	if next != l.Size {
		return fmt.Errorf("slices of layout cover %d bytes, not %d", next, l.Size)
	}
	return nil
}

// retire runs one statement that takes content away from files (deleting,
// overwriting or emptying them) and moves that content into the retention
// period. It is the only way content leaves the tree: everything that
// replaces or removes a file goes through it (setContent, deleteSubtree).
//
// ctes are the statement's common table expressions (WITH RECURSIVE is
// prepended, so they may recurse). One of them must be gone(content_id,
// path, mtime): per file that loses its content, that content (NULL for
// empty files and directories, which have none), the file's path as text[]
// and its modification time. `gramdav restore` puts the content back there.
//
// Retired content keeps its rows and its messages until the purge cleans it
// up after the retention period (see retention.go).
func retire(ctx context.Context, q querier, ctes string, args ...any) error {
	_, err := q.Exec(ctx, "WITH RECURSIVE "+ctes+`
		UPDATE contents SET deleted_at = now(), deleted_path = gone.path, deleted_mtime = gone.mtime
		FROM gone WHERE contents.id = gone.content_id`, args...)
	return err
}

// CheckPut returns the error PutFile would return because of what is at p
// now (ErrIsDir, ErrNoParent), so that a write can be refused before its
// content is uploaded.
func (s *Store) CheckPut(ctx context.Context, p Path) error {
	if len(p) == 0 {
		return ErrIsDir
	}
	l, err := resolve(ctx, s.pool, p)
	if err != nil {
		return err
	}
	if _, ok := l.parentDir(); !ok {
		return ErrNoParent
	}
	if l.found() && l.target().IsDir {
		return ErrIsDir
	}
	return nil
}

// PutFile makes l the content of the file p, creating the file or replacing
// its content, and sets its modification time, all in one transaction.
// created reports whether p is new. The content p had before is retired.
// The zero Layout makes p an empty file.
func (s *Store) PutFile(ctx context.Context, p Path, mtime time.Time, l Layout) (created bool, err error) {
	return s.PutFileThen(ctx, p, mtime, l, nil)
}

// PutFileThen is PutFile that also runs then, unless it is nil, in the same
// transaction once the file has its content. If then fails, nothing
// changes. Writers use it to forget the record of an upload whose slices
// become the file's (package content), so that the slices belong either to
// the upload or to the file, never to neither.
func (s *Store) PutFileThen(ctx context.Context, p Path, mtime time.Time, l Layout, then func(context.Context, pgx.Tx) error) (created bool, err error) {
	if len(p) == 0 {
		return false, ErrIsDir
	}
	if err := l.check(); err != nil {
		return false, err
	}
	err = s.restructure(ctx, func(tx pgx.Tx) error {
		lin, err := resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		if _, ok := lin.parentDir(); !ok {
			return ErrNoParent
		}
		if lin.found() && lin.target().IsDir {
			return ErrIsDir
		}
		contentID, err := insertContent(ctx, tx, l)
		if err != nil {
			return err
		}
		created, err = setContent(ctx, tx, lin, mtime, contentID, l.Size)
		if err != nil || then == nil {
			return err
		}
		return then(ctx, tx)
	})
	return created, err
}

// setContent makes contentID (nil for none: an empty file) of size bytes the
// content of the file at lin's path, whose parent directory exists, and sets
// its modification time. It creates the file, or retires the content the
// file had. created reports whether the file is new. Call it under the tree
// lock.
func setContent(ctx context.Context, tx pgx.Tx, lin lineage, mtime time.Time, contentID *int64, size int64) (created bool, err error) {
	if lin.found() {
		if lin.target().IsDir {
			return false, ErrIsDir
		}
		err := retire(ctx, tx, `
			gone AS (SELECT content_id, $5::text[] AS path, mtime FROM nodes WHERE id = $1),
			put AS (UPDATE nodes SET size = $2, mtime = $3, content_id = $4 WHERE id = $1)`,
			lin.target().id, size, mtime, contentID, []string(lin.path))
		if err != nil {
			return false, fmt.Errorf("replace file content: %w", err)
		}
		return false, nil
	}
	parent, ok := lin.parentDir()
	if !ok {
		return false, ErrNoParent
	}
	// Files are only created under the tree lock, so a conflict is a
	// directory created meanwhile.
	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO nodes (parent_id, name, is_dir, size, mtime, content_id) VALUES ($1, $2, false, $3, $4, $5)
		ON CONFLICT (parent_id, name) DO NOTHING
		RETURNING id`, parent.id, lin.path.name(), size, mtime, contentID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrIsDir
	}
	if err != nil {
		return false, fmt.Errorf("create file: %w", err)
	}
	return true, nil
}

// insertContent stores l and returns its content ID, or nil for the empty
// layout.
func insertContent(ctx context.Context, tx pgx.Tx, l Layout) (*int64, error) {
	if l.Size == 0 {
		return nil, nil
	}
	var id int64
	err := tx.QueryRow(ctx, "INSERT INTO contents (format, file_key, size, sha1) VALUES ($1, $2, $3, $4) RETURNING id",
		l.Format, l.FileKey, l.Size, l.SHA1).Scan(&id)
	if err != nil {
		return nil, fmt.Errorf("store content: %w", err)
	}
	var (
		seqs, locSeqs  []int32
		offsets, sizes []int64
		channels       []int64
		messages       []int32
	)
	for i, sl := range l.Slices {
		seqs = append(seqs, int32(i))
		offsets = append(offsets, sl.Offset)
		sizes = append(sizes, sl.Size)
		for _, loc := range sl.Locations {
			locSeqs = append(locSeqs, int32(i))
			channels = append(channels, loc.ChannelID)
			messages = append(messages, int32(loc.MessageID))
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO slices (content_id, seq, file_offset, size)
		SELECT $1, * FROM unnest($2::integer[], $3::bigint[], $4::bigint[])`, id, seqs, offsets, sizes)
	if err != nil {
		return nil, fmt.Errorf("store slices: %w", err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO slice_locations (content_id, seq, channel_id, message_id)
		SELECT $1, * FROM unnest($2::integer[], $3::bigint[], $4::integer[])`, id, locSeqs, channels, messages)
	if err != nil {
		return nil, fmt.Errorf("store slice locations: %w", err)
	}
	return &id, nil
}

// Layout returns how the content of file n is stored. Content stays readable
// after it is retired (until it is purged), so a read that started before an
// overwrite can finish.
func (s *Store) Layout(ctx context.Context, n Node) (Layout, error) {
	if n.IsDir {
		return Layout{}, ErrIsDir
	}
	if n.contentID == 0 {
		return Layout{}, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT c.format, c.file_key, c.size, c.sha1, s.seq, s.file_offset, s.size, l.channel_id, l.message_id,
		       l.lost_at IS NOT NULL
		FROM contents c
		JOIN slices s ON s.content_id = c.id
		JOIN slice_locations l ON l.content_id = s.content_id AND l.seq = s.seq
		WHERE c.id = $1
		ORDER BY s.seq, l.channel_id`, n.contentID)
	if err != nil {
		return Layout{}, fmt.Errorf("load layout: %w", err)
	}
	defer rows.Close()
	var l Layout
	for rows.Next() {
		var (
			seq int
			sl  Slice
			loc Location
		)
		if err := rows.Scan(&l.Format, &l.FileKey, &l.Size, &l.SHA1, &seq, &sl.Offset, &sl.Size, &loc.ChannelID, &loc.MessageID,
			&loc.Lost); err != nil {
			return Layout{}, fmt.Errorf("load layout: %w", err)
		}
		if seq == len(l.Slices) {
			l.Slices = append(l.Slices, sl)
		}
		last := &l.Slices[len(l.Slices)-1]
		last.Locations = append(last.Locations, loc)
	}
	if err := rows.Err(); err != nil {
		return Layout{}, fmt.Errorf("load layout: %w", err)
	}
	if err := l.check(); err != nil {
		return Layout{}, fmt.Errorf("content %d: %w", n.contentID, err)
	}
	return l, nil
}
