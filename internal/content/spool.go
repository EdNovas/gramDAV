package content

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gramdav/internal/encryption"
)

// The spool (CONTEXT.md: 暂存) keeps what uploads, plain PUTs and chunked
// uploads, received until Telegram has confirmed it. Each upload has its own
// directory in Options.SpoolDir, named spoolPrefix + its database ID,
// holding one file per spooled slice, named after the file offset the slice
// starts at. A slice's file is deleted as soon as Telegram has confirmed the
// slice; an upload's directory when the upload ends.
//
// Spooled slices hold the file's bytes as Telegram stores them: encrypted,
// segment by segment, when the content is encrypted (ADR-0006), else as
// received. A segment is encrypted once all its bytes have arrived, with
// the index its file offset gives it, and written at its stored offset in
// the slice's file (segment k of a slice at k*StoredSegmentSize). So a
// spooled slice can be uploaded again, or cut into smaller slices at any
// segment boundary, without encrypting anything again, and no byte of an
// encrypted file's content is on local disk as it is. Until its segment is
// complete, a byte waits in memory (upload.tail); the file's last, short
// segment is encrypted when the upload finishes. A spooled slice's size
// counts the file's bytes it holds, the tail's included.

// spoolPrefix starts the name of every upload's spool directory.
const spoolPrefix = "upload-"

// prepareSpool creates the spool directory if needed and removes what the
// uploads of an earlier run left in it. It removes only directories named
// like an upload's, so a spool_dir set to the wrong place loses nothing
// else.
func prepareSpool(dir string) error {
	if dir == "" {
		return fmt.Errorf("no spool directory configured")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create spool directory: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read spool directory: %w", err)
	}
	for _, e := range entries {
		if id, ok := strings.CutPrefix(e.Name(), spoolPrefix); ok && e.IsDir() && isDigits(id) {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return fmt.Errorf("empty spool directory: %w", err)
			}
		}
	}
	return nil
}

func isDigits(s string) bool {
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil
}

// spoolDirOf is the spool directory of the upload with database ID id.
func spoolDirOf(spool string, id int64) string {
	return filepath.Join(spool, spoolPrefix+strconv.FormatInt(id, 10))
}

// spooled is a slice of an upload in the spool: the file's bytes [offset,
// offset+size), in the file at path.
type spooled struct {
	offset int64
	size   int64
	path   string
	// f is open for writing while the slice is received.
	f *os.File
}

// newSpooled creates the spool file of the slice that starts at offset in
// the upload's spool directory dir. It fails once dir has been removed.
func newSpooled(dir string, offset int64) (*spooled, error) {
	path := filepath.Join(dir, strconv.FormatInt(offset, 10))
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create spool file: %w", err)
	}
	return &spooled{offset: offset, path: path, f: f}, nil
}

// spool writes piece, the file's next bytes, into sp, the slice being
// received, whose size does not count them yet, and returns how many of
// them it took. Unencrypted, those are the bytes written to sp's file: all
// of them unless it fails. Encrypted, those that fit in the tail's segment,
// which it spools once that is complete; none if that fails. Call it with
// the writing token.
func (u *upload) spool(ctx context.Context, sp *spooled, piece []byte) (int, error) {
	if u.content.key == nil {
		return u.writeAt(ctx, sp.f, piece, sp.size)
	}
	n := min(len(piece), encryption.SegmentSize-len(u.tail))
	u.tail = append(u.tail, piece[:n]...)
	if len(u.tail) < encryption.SegmentSize {
		return n, nil
	}
	if err := u.writeTail(ctx, sp); err != nil {
		u.tail = u.tail[:len(u.tail)-n]
		return 0, err
	}
	return n, nil
}

// writeTail encrypts the tail, the last segment received, which ends in sp,
// and writes it to sp's file. Call it with the writing token.
func (u *upload) writeTail(ctx context.Context, sp *spooled) error {
	k := sp.size / encryption.SegmentSize // the segment's number in the slice
	u.sealed = u.content.key.EncryptSegment(u.sealed[:0], sp.offset/encryption.SegmentSize+k, u.tail)
	if _, err := u.writeAt(ctx, sp.f, u.sealed, k*encryption.StoredSegmentSize); err != nil {
		return err
	}
	u.tail = u.tail[:0]
	return nil
}

// writeAt writes b at off of the spool file f and returns how many bytes
// of b it wrote: all of them unless it fails. While the disk is full it
// tries again, and fails with ErrSpoolFull once Options.Wait has passed
// without progress.
func (u *upload) writeAt(ctx context.Context, f *os.File, b []byte, off int64) (int, error) {
	var noSpaceSince time.Time
	written := 0
	for {
		n, err := u.s.o.WriteSpool(f, b[written:], off+int64(written))
		written += n
		if err == nil {
			return written, nil
		}
		if !errors.Is(err, syscall.ENOSPC) {
			return written, fmt.Errorf("write to the spool: %w", err)
		}
		if noSpaceSince.IsZero() || n > 0 {
			noSpaceSince = time.Now()
		}
		if time.Since(noSpaceSince) >= u.s.o.Wait {
			return written, fmt.Errorf("%w (%v)", ErrSpoolFull, err)
		}
		select {
		case <-time.After(min(time.Second, u.s.o.Wait/4)):
		case <-ctx.Done():
			return written, ctx.Err()
		case <-u.s.bg.Done():
			return written, ErrShuttingDown
		}
	}
}

// received closes the slice's file for writing: it holds all it gets.
func (sp *spooled) received() {
	if sp.f != nil {
		sp.f.Close()
		sp.f = nil
	}
}
