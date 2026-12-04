// Package e2e drives an in-process gramDAV server with the real rclone
// binary, configured the way the deployment docs tell admins to configure it
// (vendor = nextcloud). Each test starts its own server and database.
package e2e

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"gramdav/internal/config"
	"gramdav/internal/gramdavtest"
	"gramdav/internal/testenv"
)

// entry is one item of `rclone lsjson` output.
type entry struct {
	Path    string
	Size    int64
	ModTime time.Time
	IsDir   bool
}

func lsjson(t *testing.T, rc *testenv.Rclone, remote string, flags ...string) []entry {
	t.Helper()
	out := rc.MustRun(t, append([]string{"lsjson", remote}, flags...)...)
	var entries []entry
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		t.Fatalf("parse lsjson output %q: %v", out, err)
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return 0
	})
	return entries
}

func paths(entries []entry) []string {
	var ps []string
	for _, e := range entries {
		p := e.Path
		if e.IsDir {
			p += "/"
		}
		ps = append(ps, p)
	}
	return ps
}

func assertPaths(t *testing.T, got []entry, want ...string) {
	t.Helper()
	if !slices.Equal(paths(got), want) {
		t.Errorf("listing = %q, want %q", paths(got), want)
	}
}

func startWithRclone(t *testing.T) (*gramdavtest.Server, *testenv.Rclone) {
	t.Helper()
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)
	return s, s.Rclone(t, alice)
}

func TestMkdirCreatesNestedDirectories(t *testing.T) {
	_, rc := startWithRclone(t)

	rc.MustRun(t, "mkdir", "alice:media/films")

	assertPaths(t, lsjson(t, rc, "alice:", "-R"), "media/", "media/films/")
}

func TestTouchCreatesEmptyFileWithModTime(t *testing.T) {
	_, rc := startWithRclone(t)

	rc.MustRun(t, "touch", "-t", "2024-01-02T03:04:05", "alice:notes/empty.txt")

	entries := lsjson(t, rc, "alice:notes")
	assertPaths(t, entries, "empty.txt")
	want := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if e := entries[0]; e.Size != 0 || !e.ModTime.Equal(want) {
		t.Errorf("empty.txt: size %d, modtime %v; want size 0, modtime %v", e.Size, e.ModTime, want)
	}
}

func TestMovetoRenamesFileAndKeepsModTime(t *testing.T) {
	_, rc := startWithRclone(t)
	rc.MustRun(t, "touch", "-t", "2024-01-02T03:04:05", "alice:inbox/a.txt")
	rc.MustRun(t, "mkdir", "alice:archive")

	rc.MustRun(t, "moveto", "alice:inbox/a.txt", "alice:archive/b.txt")

	entries := lsjson(t, rc, "alice:", "-R")
	assertPaths(t, entries, "archive/", "archive/b.txt", "inbox/")
	want := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if e := entries[1]; !e.ModTime.Equal(want) {
		t.Errorf("archive/b.txt modtime = %v, want %v", e.ModTime, want)
	}
}

func TestMoveMovesWholeDirectory(t *testing.T) {
	_, rc := startWithRclone(t)
	rc.MustRun(t, "touch", "alice:shows/s01/e01.mkv")
	rc.MustRun(t, "touch", "alice:shows/notes.txt")
	rc.MustRun(t, "mkdir", "alice:library")

	rc.MustRun(t, "move", "alice:shows", "alice:library/shows")

	assertPaths(t, lsjson(t, rc, "alice:", "-R"),
		"library/", "library/shows/", "library/shows/notes.txt", "library/shows/s01/", "library/shows/s01/e01.mkv")
}

func TestRmdirRemovesEmptyDirectory(t *testing.T) {
	_, rc := startWithRclone(t)
	rc.MustRun(t, "mkdir", "alice:keep")
	rc.MustRun(t, "mkdir", "alice:gone")

	rc.MustRun(t, "rmdir", "alice:gone")

	assertPaths(t, lsjson(t, rc, "alice:", "-R"), "keep/")
}

func TestPurgeRemovesDirectoryAndEverythingInIt(t *testing.T) {
	_, rc := startWithRclone(t)
	rc.MustRun(t, "touch", "alice:old/a/1.txt")
	rc.MustRun(t, "touch", "alice:old/2.txt")
	rc.MustRun(t, "touch", "alice:keep.txt")

	rc.MustRun(t, "purge", "alice:old")

	assertPaths(t, lsjson(t, rc, "alice:", "-R"), "keep.txt")
}

func TestAboutReportsConfiguredQuota(t *testing.T) {
	s := gramdavtest.Start(t, gramdavtest.WithConfig(func(c *config.Config) {
		c.WebDAV.Quota = 3 << 40 // 3 TiB
	}))
	alice := s.AddCredential(t, "alice", false)
	rc := s.Rclone(t, alice)
	rc.MustRun(t, "touch", "alice:dir/empty.txt")

	out := rc.MustRun(t, "about", "--json", "alice:")

	var about struct{ Total, Used, Free int64 }
	if err := json.Unmarshal([]byte(out), &about); err != nil {
		t.Fatalf("parse about output %q: %v", out, err)
	}
	// The only file is empty; content_test.go checks usage with content.
	if about.Total != 3<<40 || about.Used != 0 || about.Free != 3<<40 {
		t.Errorf("about = %+v, want total = free = 3 TiB, used = 0", about)
	}
}

func TestTouchExistingFileChangesItsModTime(t *testing.T) {
	_, rc := startWithRclone(t)
	rc.MustRun(t, "touch", "-t", "2024-01-02T03:04:05", "alice:empty.txt")

	rc.MustRun(t, "touch", "-t", "2025-06-07T08:09:10", "alice:empty.txt")

	entries := lsjson(t, rc, "alice:")
	assertPaths(t, entries, "empty.txt")
	want := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)
	if e := entries[0]; e.Size != 0 || !e.ModTime.Equal(want) {
		t.Errorf("empty.txt: size %d, modtime %v; want size 0, modtime %v", e.Size, e.ModTime, want)
	}
}
