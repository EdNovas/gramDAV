package e2e

import (
	"testing"

	"gramdav/internal/gramdavtest"
)

func TestReadOnlyCredentialCanListButNotWrite(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)
	viewer := s.AddCredential(t, "viewer", true)
	rc := s.Rclone(t, alice, viewer)
	rc.MustRun(t, "touch", "alice:films/a.mkv")

	// All access credentials see the same tree.
	assertPaths(t, lsjson(t, rc, "viewer:", "-R"), "films/", "films/a.mkv")

	writes := [][]string{
		{"mkdir", "viewer:new"},
		{"touch", "viewer:films/b.mkv"},
		{"touch", "viewer:films/a.mkv"},
		{"moveto", "viewer:films/a.mkv", "viewer:films/c.mkv"},
		{"move", "viewer:films", "viewer:moved"},
		{"deletefile", "viewer:films/a.mkv"},
		{"purge", "viewer:films"},
	}
	for _, args := range writes {
		if _, err := rc.Run(args...); err == nil {
			t.Errorf("rclone %q as read-only credential succeeded", args)
		}
	}

	assertPaths(t, lsjson(t, rc, "alice:", "-R"), "films/", "films/a.mkv")
}
