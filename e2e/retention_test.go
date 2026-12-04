package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"gramdav/internal/encryption"
	"gramdav/internal/gramdavtest"
	"gramdav/internal/telegram"
	"gramdav/internal/telegram/fake"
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

func TestContentOfARecursivelyDeletedDirectoryAndOfAFileMovedOverIsRestored(t *testing.T) {
	s, alice, rc := startWithStorage(t)
	files := map[string][]byte{
		"a/x.bin":   randomBytes(1, 10<<10),
		"a/b/y.bin": randomBytes(2, 20<<10),
		"c.bin":     randomBytes(3, 30<<10),
	}
	local := writeLocal(t, files)
	rc.MustRun(t, "copy", local, "alice:top")
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "top/new.bin"), &alice, nil, "new content"), http.StatusCreated, "PUT new.bin")

	rc.MustRun(t, "purge", "alice:top/a")
	expectStatus(t, s.Do(t, "MOVE", davPath("alice", "top/new.bin"), &alice,
		map[string]string{"Destination": s.URL + davPath("alice", "top/c.bin"), "Overwrite": "T"}, ""),
		http.StatusNoContent, "MOVE over c.bin")

	underA := retained(t, s, "/top/a")
	var ids []string
	for _, r := range underA {
		ids = append(ids, r["ID"])
	}
	if got := retainedPaths(underA); !slices.Equal(got, []string{"/top/a/b/y.bin", "/top/a/x.bin"}) {
		t.Fatalf("restore list /top/a shows %q, want the two files of the deleted directory", got)
	}
	restore(t, s, ids...)
	restore(t, s, "-overwrite", retainedAt(t, s, "/top/c.bin")["ID"])

	rc.MustRun(t, "check", "--download", local, "alice:top")
}

// retainedPaths returns the sorted PATH column of restore list rows.
func retainedPaths(rows []map[string]string) []string {
	var ps []string
	for _, r := range rows {
		ps = append(ps, r["PATH"])
	}
	slices.Sort(ps)
	return ps
}

func TestFileThatRcloneDeletesAfterAFailedOverwriteIsRestored(t *testing.T) {
	s, _, rc := startWithStorage(t)
	old := writeLocal(t, map[string][]byte{"a.bin": randomBytes(1, 100<<10)})
	rc.MustRun(t, "copy", old, "alice:dir")
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error {
		if c.Method == fake.MethodSendDocument {
			return &telegram.RPCError{Code: 500, Type: "INTERNAL"}
		}
		return nil
	})

	if _, err := rc.Run("copy", writeLocal(t, map[string][]byte{"a.bin": randomBytes(2, 120<<10)}), "alice:dir"); err == nil {
		t.Fatal("rclone copy succeeded although Telegram refused every upload")
	}

	// rclone deletes a file whose overwrite failed; gramDAV does as told.
	assertPaths(t, lsjson(t, rc, "alice:dir"))
	restore(t, s, retainedAt(t, s, "/dir/a.bin")["ID"])
	rc.MustRun(t, "check", "--download", old, "alice:dir")
}

func TestOverwrittenContentIsRestoredElsewhereOrOverTheFileOnlyWhenAsked(t *testing.T) {
	s, alice, rc := startWithStorage(t)
	path := davPath("alice", "a.txt")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, "first"), http.StatusCreated, "PUT first")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, "second"), http.StatusNoContent, "PUT second")
	first := retainedAt(t, s, "/a.txt")["ID"]

	restore(t, s, "-to", "/old/first.txt", first)

	if got := s.Do(t, "GET", davPath("alice", "old/first.txt"), &alice, nil, ""); got.Body != "first" {
		t.Errorf("restored copy holds %q, want %q", got.Body, "first")
	}
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, "third"), http.StatusNoContent, "PUT third")
	second := retainedAt(t, s, "/a.txt")["ID"]

	if _, err := s.CLI(t, "restore", second); err == nil {
		t.Error("restore over an existing file without -overwrite succeeded")
	}
	if got := s.Do(t, "GET", path, &alice, nil, ""); got.Body != "third" {
		t.Errorf("after a refused restore the file holds %q, want %q", got.Body, "third")
	}

	restore(t, s, "-overwrite", second)

	if got := s.Do(t, "GET", path, &alice, nil, ""); got.Body != "second" {
		t.Errorf("after restore -overwrite the file holds %q, want %q", got.Body, "second")
	}
	third := retainedAt(t, s, "/a.txt")["ID"]
	restore(t, s, "-to", "third.txt", third)
	if got := s.Do(t, "GET", davPath("alice", "third.txt"), &alice, nil, ""); got.Body != "third" {
		t.Errorf("the content replaced by restore -overwrite holds %q, want %q", got.Body, "third")
	}
	var about struct{ Used int64 }
	if err := json.Unmarshal([]byte(rc.MustRun(t, "about", "--json", "alice:")), &about); err != nil {
		t.Fatal(err)
	}
	if want := int64(len("first") + len("second") + len("third")); about.Used != want {
		t.Errorf("quota used = %d, want the %d bytes of the three files now in the tree", about.Used, want)
	}
}

// retention is the default retention period.
const retention = 7 * 24 * time.Hour

// recordedMessages is the number of slice messages gramDAV records, summed
// over `gramdav channel list`.
func recordedMessages(t *testing.T, s *gramdavtest.Server) int {
	t.Helper()
	n := 0
	for _, r := range listRows(t, s, "channel") {
		m, err := strconv.Atoi(r["MESSAGES"])
		if err != nil {
			t.Fatalf("channel list: MESSAGES %q: %v", r["MESSAGES"], err)
		}
		n += m
	}
	return n
}

func TestContentIsPurgedFromChannelsAndDatabaseOnlyAfterTheRetentionPeriod(t *testing.T) {
	s, alice, _ := startWithStorage(t, gramdavtest.WithPurgeInterval(20*time.Millisecond))
	path := davPath("alice", "a.bin")
	current := string(randomBytes(2, 50<<10))
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, "overwritten"), http.StatusCreated, "PUT a.bin")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, current), http.StatusNoContent, "PUT a.bin again")
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "b.bin"), &alice, nil, "deleted"), http.StatusCreated, "PUT b.bin")
	expectStatus(t, s.Do(t, "DELETE", davPath("alice", "b.bin"), &alice, nil, ""), http.StatusNoContent, "DELETE b.bin")

	s.Clock.Advance(retention - time.Minute)
	time.Sleep(300 * time.Millisecond) // many purge intervals

	if n := messageCount(s); n != 3 {
		t.Fatalf("within the retention period the channels hold %d messages, want 3", n)
	}
	if rows := retained(t, s); len(rows) != 2 {
		t.Fatalf("within the retention period restore list shows %v, want 2 rows", rows)
	}

	s.Clock.Advance(2 * time.Minute)

	eventually(t, "the retired content's messages are deleted", func() bool { return messageCount(s) == 1 })
	eventually(t, "the retired content's records are deleted", func() bool { return recordedMessages(t, s) == 1 })
	if rows := retained(t, s); len(rows) != 0 {
		t.Errorf("after the retention period restore list shows %v, want nothing", rows)
	}
	if got := s.Do(t, "GET", path, &alice, nil, ""); got.Body != current {
		t.Errorf("after the purge GET a.bin returns %d bytes that differ from its current content", len(got.Body))
	}
}

func TestPurgeInterruptedByARestartLeavesNoRecordOfDeletedMessages(t *testing.T) {
	// 150 slices of one encrypted segment each: the purge deletes 100
	// messages, then the server stops while it deletes the other 50.
	s, alice, _ := startWithStorage(t, withSliceSize(encryption.StoredSegmentSize), gramdavtest.WithPurgeInterval(20*time.Millisecond))
	data := randomBytes(1, 150*encryption.SegmentSize)
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "a.bin"), &alice, nil, string(data)), http.StatusCreated, "PUT a.bin")
	expectStatus(t, s.Do(t, "DELETE", davPath("alice", "a.bin"), &alice, nil, ""), http.StatusNoContent, "DELETE a.bin")
	id := retainedAt(t, s, "/a.bin")["ID"]
	var deletes atomic.Int64
	interrupted := make(chan struct{})
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method == fake.MethodDeleteMessages && deletes.Add(1) == 2 {
			close(interrupted)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})

	s.Clock.Advance(retention + time.Minute)
	<-interrupted

	if n := messageCount(s); n != 50 {
		t.Fatalf("when the purge is interrupted the channels hold %d messages, want 50", n)
	}
	if _, err := s.CLI(t, "restore", id); err == nil {
		t.Error("restore of content whose messages are partly deleted succeeded")
	}
	if rows := retained(t, s); len(rows) != 0 {
		t.Errorf("restore list shows content whose messages are partly deleted: %v", rows)
	}

	s.Restart(t)

	eventually(t, "the restarted server finishes the purge", func() bool {
		return messageCount(s) == 0 && recordedMessages(t, s) == 0
	})
	if exists(t, s, alice, "a.bin") {
		t.Error("a.bin is back after the restart")
	}
}

func TestDeletingADirectoryOfManyFilesReturnsAtOnceAndThePurgeCleansUpLater(t *testing.T) {
	s, alice, _ := startWithStorage(t, gramdavtest.WithPurgeInterval(20*time.Millisecond))
	// Hold the purge inside a deletion, so that it runs no statements while
	// they are counted.
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "blocker"), &alice, nil, "blocker"), http.StatusCreated, "PUT blocker")
	expectStatus(t, s.Do(t, "DELETE", davPath("alice", "blocker"), &alice, nil, ""), http.StatusNoContent, "DELETE blocker")
	var deletes atomic.Int64
	purging, release := make(chan struct{}), make(chan struct{})
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method == fake.MethodDeleteMessages && deletes.Add(1) == 1 {
			close(purging)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	s.Clock.Advance(retention + time.Minute)
	<-purging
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
			if resp := s.Do(t, "PUT", davPath("alice", p), &alice, nil, p); resp.Status != http.StatusCreated {
				t.Fatalf("PUT %s: status %d", p, resp.Status)
			}
		}
	}
	fill("small", 2)
	fill("big", 500)
	statementsToDelete := func(dir string) int64 {
		t.Helper()
		before := s.Statements()
		expectStatus(t, s.Do(t, "DELETE", davPath("alice", dir)+"/", &alice, nil, ""), http.StatusNoContent, "DELETE "+dir)
		return s.Statements() - before
	}

	small := statementsToDelete("small")
	big := statementsToDelete("big")

	if big != small {
		t.Errorf("deleting a directory of 500 files ran %d statements; deleting one of 2 files ran %d", big, small)
	}
	if n := deletes.Load(); n != 1 {
		t.Errorf("deleting directories sent %d message deletions to Telegram, want none", n-1)
	}
	if n := messageCount(s); n != 503 {
		t.Errorf("right after the deletes the channels hold %d messages, want all 503 still", n)
	}
	close(release)
	eventually(t, "the purge deletes every message and record", func() bool {
		return messageCount(s) == 0 && recordedMessages(t, s) == 0
	})
}

func TestPurgeWaitsOutFloodWaitsWhileReadsAndWritesGoOn(t *testing.T) {
	s, alice, _ := startWithStorage(t, gramdavtest.WithPurgeInterval(20*time.Millisecond))
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "old.bin"), &alice, nil, "old"), http.StatusCreated, "PUT old.bin")
	expectStatus(t, s.Do(t, "DELETE", davPath("alice", "old.bin"), &alice, nil, ""), http.StatusNoContent, "DELETE old.bin")
	const wait = 2 * time.Second
	var deletes atomic.Int64
	flooded := make(chan time.Time, 1)
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error {
		if c.Method == fake.MethodDeleteMessages && deletes.Add(1) == 1 {
			flooded <- time.Now()
			return &telegram.FloodWaitError{Duration: wait}
		}
		return nil
	})

	s.Clock.Advance(retention + time.Minute)
	floodedAt := <-flooded

	expectStatus(t, s.Do(t, "PUT", davPath("alice", "new.bin"), &alice, nil, "new"), http.StatusCreated, "PUT during the flood wait")
	if got := s.Do(t, "GET", davPath("alice", "new.bin"), &alice, nil, ""); got.Body != "new" {
		t.Errorf("GET during the flood wait returned %q, want %q", got.Body, "new")
	}
	if waited := time.Since(floodedAt); waited >= wait {
		t.Errorf("PUT and GET took until %v into the purge's flood wait of %v", waited, wait)
	}
	if n := messageCount(s); n != 2 {
		t.Errorf("during the flood wait the channels hold %d messages, want old.bin's still and new.bin's", n)
	}
	eventually(t, "the purge deletes old.bin's message after the wait", func() bool { return messageCount(s) == 1 })
	if since := time.Since(floodedAt); since < wait {
		t.Errorf("the purge tried again %v after the flood wait, before the %v Telegram asked for", since, wait)
	}
	if n := deletes.Load(); n != 2 {
		t.Errorf("the purge sent %d deletions, want the flooded one and one more", n)
	}
}
