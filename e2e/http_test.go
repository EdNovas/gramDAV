package e2e

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gramdav/internal/gramdavtest"
)

// These tests send raw WebDAV requests where rclone cannot show the
// behavior: status codes, and requests rclone never sends.

func davPath(user, p string) string { return "/dav/files/" + user + "/" + p }

func expectStatus(t *testing.T, got gramdavtest.Response, want int, what string) {
	t.Helper()
	if got.Status != want {
		t.Errorf("%s: status %d, want %d (body %q)", what, got.Status, want, got.Body)
	}
}

// exists reports whether p exists, using PROPFIND as alice.
func exists(t *testing.T, s *gramdavtest.Server, alice gramdavtest.Credential, p string) bool {
	t.Helper()
	resp := s.Do(t, "PROPFIND", davPath(alice.Name, p), &alice, map[string]string{"Depth": "0"}, "")
	switch resp.Status {
	case http.StatusMultiStatus:
		return true
	case http.StatusNotFound:
		return false
	}
	t.Fatalf("PROPFIND %s: status %d", p, resp.Status)
	return false
}

func TestWrongOrMissingCredentialsGet401(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)
	path := davPath("alice", "")
	depth := map[string]string{"Depth": "0"}

	for name, cred := range map[string]*gramdavtest.Credential{
		"no credentials": nil,
		"wrong password": {Name: "alice", Password: alice.Password + "x"},
		"unknown name":   {Name: "mallory", Password: alice.Password},
	} {
		resp := s.Do(t, "PROPFIND", path, cred, depth, "")
		expectStatus(t, resp, http.StatusUnauthorized, name)
		if !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic") {
			t.Errorf("%s: WWW-Authenticate = %q, want a Basic challenge", name, resp.Header.Get("WWW-Authenticate"))
		}
	}
	expectStatus(t, s.Do(t, "PROPFIND", path, &alice, depth, ""), http.StatusMultiStatus, "correct credentials")
}

func TestRemovedCredentialGets401(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)

	if _, err := s.CLI(t, "credential", "remove", "alice"); err != nil {
		t.Fatal(err)
	}

	resp := s.Do(t, "PROPFIND", davPath("alice", ""), &alice, map[string]string{"Depth": "0"}, "")
	expectStatus(t, resp, http.StatusUnauthorized, "PROPFIND with removed credential")
}

func TestPathUserMustBeTheAuthenticatedCredential(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)
	s.AddCredential(t, "bob", false)
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "a.txt"), &alice, nil, ""), http.StatusCreated, "PUT as alice")

	expectStatus(t, s.Do(t, "PROPFIND", davPath("bob", ""), &alice, map[string]string{"Depth": "1"}, ""),
		http.StatusForbidden, "PROPFIND under bob's path as alice")
	expectStatus(t, s.Do(t, "DELETE", davPath("bob", "a.txt"), &alice, nil, ""),
		http.StatusForbidden, "DELETE under bob's path as alice")
	expectStatus(t, s.Do(t, "MOVE", davPath("alice", "a.txt"), &alice,
		map[string]string{"Destination": s.URL + davPath("bob", "b.txt")}, ""),
		http.StatusForbidden, "MOVE to bob's path as alice")

	if !exists(t, s, alice, "a.txt") || exists(t, s, alice, "b.txt") {
		t.Error("refused requests changed the tree")
	}
}

func TestReadOnlyCredentialWritesGet403(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)
	viewer := s.AddCredential(t, "viewer", true)
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "a.txt"), &alice, nil, ""), http.StatusCreated, "PUT as alice")

	dest := map[string]string{"Destination": s.URL + davPath("viewer", "b.txt")}
	for _, req := range []struct {
		method, path string
		header       map[string]string
		body         string
	}{
		{"PUT", "new.txt", nil, ""},
		{"MKCOL", "dir", nil, ""},
		{"DELETE", "a.txt", nil, ""},
		{"MOVE", "a.txt", dest, ""},
		{"COPY", "a.txt", dest, ""},
		{"PROPPATCH", "a.txt", nil, `<?xml version="1.0"?><d:propertyupdate xmlns:d="DAV:"><d:set><d:prop><d:lastmodified>1</d:lastmodified></d:prop></d:set></d:propertyupdate>`},
	} {
		resp := s.Do(t, req.method, davPath("viewer", req.path), &viewer, req.header, req.body)
		expectStatus(t, resp, http.StatusForbidden, req.method+" as read-only credential")
	}
	expectStatus(t, s.Do(t, "PROPFIND", davPath("viewer", ""), &viewer, map[string]string{"Depth": "1"}, ""),
		http.StatusMultiStatus, "PROPFIND as read-only credential")
	if !exists(t, s, alice, "a.txt") || exists(t, s, alice, "b.txt") || exists(t, s, alice, "new.txt") || exists(t, s, alice, "dir") {
		t.Error("refused requests changed the tree")
	}
}

func TestPutWithContentWithoutWorkersGets503AndCreatesNothing(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)

	resp := s.Do(t, "PUT", davPath("alice", "a.txt"), &alice, nil, "hello")

	expectStatus(t, resp, http.StatusServiceUnavailable, "PUT with content and no Worker")
	if exists(t, s, alice, "a.txt") {
		t.Error("refused PUT created the file")
	}
}

func TestMoveHonorsOverwriteHeader(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)
	put := func(name, mtime string) {
		t.Helper()
		expectStatus(t, s.Do(t, "PUT", davPath("alice", name), &alice, map[string]string{"X-OC-Mtime": mtime}, ""),
			http.StatusCreated, "PUT "+name)
	}
	mtimeOf := func(name string) string {
		t.Helper()
		body := s.Do(t, "PROPFIND", davPath("alice", name), &alice, map[string]string{"Depth": "0"}, "").Body
		_, rest, _ := strings.Cut(body, "<d:getlastmodified>")
		v, _, _ := strings.Cut(rest, "<")
		return v
	}
	put("src.txt", "1700000000")  // Tue, 14 Nov 2023 22:13:20 GMT
	put("dest.txt", "1600000000") // Sun, 13 Sep 2020 12:26:40 GMT
	move := func(overwrite string) gramdavtest.Response {
		h := map[string]string{"Destination": s.URL + davPath("alice", "dest.txt")}
		if overwrite != "" {
			h["Overwrite"] = overwrite
		}
		return s.Do(t, "MOVE", davPath("alice", "src.txt"), &alice, h, "")
	}

	expectStatus(t, move("F"), http.StatusPreconditionFailed, "MOVE onto existing file with Overwrite: F")
	if !exists(t, s, alice, "src.txt") || mtimeOf("dest.txt") != "Sun, 13 Sep 2020 12:26:40 GMT" {
		t.Error("MOVE with Overwrite: F changed the tree")
	}

	expectStatus(t, move("T"), http.StatusNoContent, "MOVE onto existing file with Overwrite: T")
	if exists(t, s, alice, "src.txt") || mtimeOf("dest.txt") != "Tue, 14 Nov 2023 22:13:20 GMT" {
		t.Error("MOVE with Overwrite: T did not replace dest.txt with src.txt")
	}
}

func TestMoveRefusesImpossibleDestinations(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)
	for _, dir := range []string{"a", "a/b"} {
		expectStatus(t, s.Do(t, "MKCOL", davPath("alice", dir), &alice, nil, ""), http.StatusCreated, "MKCOL "+dir)
	}
	move := func(src, dst string) gramdavtest.Response {
		return s.Do(t, "MOVE", davPath("alice", src), &alice,
			map[string]string{"Destination": s.URL + davPath("alice", dst), "Overwrite": "T"}, "")
	}

	expectStatus(t, move("a", "a/b/c"), http.StatusForbidden, "MOVE a directory into itself")
	expectStatus(t, move("a/b", "a"), http.StatusForbidden, "MOVE a directory over its parent")
	expectStatus(t, move("a", "a"), http.StatusForbidden, "MOVE onto itself")
	expectStatus(t, move("a", "missing/a"), http.StatusConflict, "MOVE into a missing directory")
	expectStatus(t, move("missing", "x"), http.StatusNotFound, "MOVE a missing source")

	if !exists(t, s, alice, "a/b") {
		t.Error("refused moves changed the tree")
	}
}

func TestMovingDirectoryRunsSameNumberOfStatementsWhateverItHolds(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)
	fill := func(dir string, files int) {
		t.Helper()
		for _, d := range []string{dir, dir + "/sub"} {
			expectStatus(t, s.Do(t, "MKCOL", davPath("alice", d), &alice, nil, ""), http.StatusCreated, "MKCOL "+d)
		}
		for i := range files {
			p := fmt.Sprintf("%s/f%04d", dir, i)
			if i%2 == 1 {
				p = fmt.Sprintf("%s/sub/f%04d", dir, i)
			}
			if resp := s.Do(t, "PUT", davPath("alice", p), &alice, nil, ""); resp.Status != http.StatusCreated {
				t.Fatalf("PUT %s: status %d", p, resp.Status)
			}
		}
	}
	fill("small", 2)
	fill("big", 1000)
	statementsToMove := func(src, dst string) int64 {
		t.Helper()
		before := s.Statements()
		resp := s.Do(t, "MOVE", davPath("alice", src)+"/", &alice,
			map[string]string{"Destination": s.URL + davPath("alice", dst) + "/", "Overwrite": "T"}, "")
		expectStatus(t, resp, http.StatusCreated, "MOVE "+src)
		return s.Statements() - before
	}

	small := statementsToMove("small", "small-moved")
	big := statementsToMove("big", "big-moved")

	t.Logf("statements per directory MOVE: %d", small)
	if small == 0 {
		t.Fatal("no statements counted; the statement counter is not wired up")
	}
	if big != small {
		t.Errorf("moving a directory of 1000 files ran %d statements; moving one of 2 files ran %d", big, small)
	}
	listing := s.Do(t, "PROPFIND", davPath("alice", "big-moved/sub"), &alice, map[string]string{"Depth": "1"}, "")
	if n := strings.Count(listing.Body, "<d:response>"); n != 501 {
		t.Errorf("big-moved/sub lists %d entries, want itself and 500 files", n)
	}
}

func TestHealthReportsDatabaseAvailable(t *testing.T) {
	s := gramdavtest.Start(t)

	expectStatus(t, s.Do(t, "GET", "/healthz", nil, nil, ""), http.StatusOK, "GET /healthz")
}

func TestCopyIsNotImplementedAndChangesNothing(t *testing.T) {
	s := gramdavtest.Start(t)
	alice := s.AddCredential(t, "alice", false)
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "src.txt"), &alice, map[string]string{"X-OC-Mtime": "1700000000"}, ""), http.StatusCreated, "PUT src.txt")
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "taken.txt"), &alice, map[string]string{"X-OC-Mtime": "1600000000"}, ""), http.StatusCreated, "PUT taken.txt")
	before := s.Do(t, "PROPFIND", davPath("alice", ""), &alice, map[string]string{"Depth": "1"}, "").Body

	for _, dst := range []string{"copy.txt", "taken.txt"} {
		resp := s.Do(t, "COPY", davPath("alice", "src.txt"), &alice,
			map[string]string{"Destination": s.URL + davPath("alice", dst), "Overwrite": "T"}, "")
		expectStatus(t, resp, http.StatusNotImplemented, "COPY to "+dst)
	}

	after := s.Do(t, "PROPFIND", davPath("alice", ""), &alice, map[string]string{"Depth": "1"}, "").Body
	if after != before {
		t.Errorf("COPY changed the tree:\nbefore %s\nafter  %s", before, after)
	}
}
