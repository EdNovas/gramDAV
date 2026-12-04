package content

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The spool (CONTEXT.md: 暂存) keeps what uploads, plain PUTs and chunked
// uploads, received until Telegram has confirmed it. Each upload has its own directory in
// Options.SpoolDir, named spoolPrefix + its database ID, holding one file per
// spooled slice, named after the file offset the slice starts at. A slice's
// file is deleted as soon as Telegram has confirmed the slice; an upload's
// directory when the upload ends.
//
// Spooled slices hold the file's bytes as received (unencrypted): a slice
// is encrypted on its way to Telegram (uploadSlice), and since encryption is
// deterministic per file key and segment, a spooled slice can be uploaded
// again, or cut into smaller slices at any segment boundary, without
// changing a byte of what was stored before (ADR-0006). The master key that
// would protect the spool lives on the same machine anyway.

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

// received closes the slice's file for writing: it holds all it gets.
func (sp *spooled) received() {
	if sp.f != nil {
		sp.f.Close()
		sp.f = nil
	}
}
