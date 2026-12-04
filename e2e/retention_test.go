package e2e

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gramdav/internal/gramdavtest"
)

// retained returns the rows of `gramdav restore list` (with args), keyed by
// column header.
func retained(t *testing.T, s *gramdavtest.Server, args ...string) []map[string]string {
	t.Helper()
	out, err := s.CLI(t, append([]string{"restore", "list"}, args...)...)
	if err != nil {
		t.Fatalf("restore list: %v", err)
	}
	return parseTable(t, out)
}

// retainedAt returns the one row of `gramdav restore list` for path.
func retainedAt(t *testing.T, s *gramdavtest.Server, path string) map[string]string {
	t.Helper()
	var found []map[string]string
	for _, r := range retained(t, s) {
		if r["PATH"] == path {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("restore list has %d rows for %s, want 1: %v", len(found), path, retained(t, s))
	}
	return found[0]
}

func restore(t *testing.T, s *gramdavtest.Server, args ...string) {
	t.Helper()
	if _, err := s.CLI(t, append([]string{"restore"}, args...)...); err != nil {
		t.Fatalf("restore %v: %v", args, err)
	}
}

func TestDeletedFileIsListedAndRestoredToItsPathWithItsContentAndModTime(t *testing.T) {
	s, _, rc := startWithStorage(t)
	local := writeLocal(t, map[string][]byte{"a.bin": randomBytes(1, 300<<10)})
	written := time.Date(2023, 4, 5, 6, 7, 8, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(local, "a.bin"), written, written); err != nil {
		t.Fatal(err)
	}
	rc.MustRun(t, "copy", local, "alice:dir")
	before := time.Now().Add(-time.Minute)
	rc.MustRun(t, "deletefile", "alice:dir/a.bin")

	row := retainedAt(t, s, "/dir/a.bin")
	if row["SIZE"] != "300 KiB" {
		t.Errorf("restore list shows size %q, want 300 KiB", row["SIZE"])
	}
	if d, err := time.ParseInLocation("2006-01-02 15:04:05", row["DELETED"], time.Local); err != nil || d.Before(before) || d.After(time.Now()) {
		t.Errorf("restore list shows deletion time %q, want about now", row["DELETED"])
	}

	restore(t, s, row["ID"])

	rc.MustRun(t, "check", "--download", local, "alice:dir")
	if e := lsjson(t, rc, "alice:dir"); len(e) != 1 || !e[0].ModTime.Equal(written) {
		t.Errorf("after restore: listing %+v, want a.bin modified %v", e, written)
	}
	if rows := retained(t, s); len(rows) != 0 {
		t.Errorf("restored content is still listed as retained: %v", rows)
	}
}
