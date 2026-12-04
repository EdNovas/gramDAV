package e2e

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gramdav/internal/config"
	"gramdav/internal/gramdavtest"
	"gramdav/internal/telegram"
	"gramdav/internal/telegram/fake"
)

// sliceMessage is a message in a fake storage channel.
type sliceMessage struct {
	channel int64
	id      int
}

// allMessages returns every live message in the fake storage channels.
func allMessages(s *gramdavtest.Server) map[sliceMessage]bool {
	all := map[sliceMessage]bool{}
	for _, ch := range s.Telegram.Channels() {
		for _, m := range s.Telegram.Messages(ch.ID) {
			all[sliceMessage{ch.ID, m.ID}] = true
		}
	}
	return all
}

// putFile PUTs data to p as cred and returns the messages that hold its
// slices, in slice order (slices are uploaded one after the other, so
// message IDs grow with the slice number).
func putFile(t *testing.T, s *gramdavtest.Server, cred gramdavtest.Credential, p string, data []byte) []sliceMessage {
	t.Helper()
	before := allMessages(s)
	expectStatus(t, s.Do(t, "PUT", davPath(cred.Name, p), &cred, nil, string(data)), http.StatusCreated, "PUT "+p)
	var added []sliceMessage
	for m := range allMessages(s) {
		if !before[m] {
			added = append(added, m)
		}
	}
	slices.SortFunc(added, func(a, b sliceMessage) int {
		return cmp.Or(cmp.Compare(a.channel, b.channel), cmp.Compare(a.id, b.id))
	})
	return added
}

// damagedRows runs `gramdav damaged` and returns its rows keyed by column
// header.
func damagedRows(t *testing.T, s *gramdavtest.Server) []map[string]string {
	t.Helper()
	out, err := s.CLI(t, "damaged")
	if err != nil {
		t.Fatalf("gramdav damaged: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	header := columnSep.Split(strings.TrimSpace(lines[0]), -1)
	if header[0] != "PATH" {
		t.Fatalf("gramdav damaged printed no table header:\n%s", out)
	}
	var rows []map[string]string
	for _, line := range lines[1:] {
		fields := columnSep.Split(strings.TrimSpace(line), -1)
		row := map[string]string{}
		for i, h := range header {
			if i < len(fields) {
				row[h] = fields[i]
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// expectDamaged checks that `gramdav damaged` lists exactly the files in
// want (path -> columns).
func expectDamaged(t *testing.T, s *gramdavtest.Server, want map[string]map[string]string) {
	t.Helper()
	rows := damagedRows(t, s)
	if len(rows) != len(want) {
		t.Errorf("gramdav damaged lists %d files, want %d: %v", len(rows), len(want), rows)
	}
	for _, r := range rows {
		cols, ok := want[r["PATH"]]
		if !ok {
			t.Errorf("gramdav damaged lists %s, which is not damaged (row %v)", r["PATH"], r)
			continue
		}
		expectRow(t, r, cols)
	}
}

func TestCheckFindsAGoneSliceMessageAndDamagedListsItsFile(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	expectStatus(t, s.Do(t, "MKCOL", davPath("alice", "media"), &alice, nil, ""), http.StatusCreated, "MKCOL media")
	film := putFile(t, s, alice, "media/film.mkv", randomBytes(1, 3*testSliceBytes-5))
	putFile(t, s, alice, "media/other.bin", randomBytes(2, 1000))
	if len(film) != 3 {
		t.Fatalf("film.mkv went into %d messages, want 3", len(film))
	}
	s.Telegram.DeleteMessage(film[1].channel, film[1].id)
	expectDamaged(t, s, nil)

	out, err := s.CLI(t, "check")

	if err != nil {
		t.Fatalf("gramdav check: %v", err)
	}
	if !strings.Contains(out, "4 slice messages") || !strings.Contains(out, "1 damaged file") {
		t.Errorf("gramdav check printed %q, want it to tell 4 slice messages checked and 1 damaged file", out)
	}
	expectDamaged(t, s, map[string]map[string]string{
		"/media/film.mkv": {"SIZE": fmt.Sprint(3*testSliceBytes - 5), "SLICES": "3", "LOST": "2"},
	})
}

func TestReadingADamagedFileFailsAndOtherFilesStillRead(t *testing.T) {
	s, alice, rc := startWithStorage(t, withSliceSize(testSliceSize))
	film := putFile(t, s, alice, "film.mkv", randomBytes(1, 3*testSliceBytes))
	other := randomBytes(2, 2*testSliceBytes)
	putFile(t, s, alice, "other.bin", other)
	s.Telegram.DeleteMessage(film[2].channel, film[2].id)
	if _, err := s.CLI(t, "check"); err != nil {
		t.Fatalf("gramdav check: %v", err)
	}

	// Even a range in a slice that is still there: the file is damaged.
	for _, h := range []map[string]string{nil, {"Range": "bytes=0-99"}} {
		resp := s.Do(t, "GET", davPath("alice", "film.mkv"), &alice, h, "")
		// rclone retries 5xx answers; a damaged file stays damaged, so it
		// gets an error rclone does not retry.
		expectStatus(t, resp, http.StatusGone, fmt.Sprintf("GET of the damaged file with header %v", h))
	}
	if _, err := rc.Run("cat", "alice:film.mkv"); err == nil {
		t.Error("rclone cat of the damaged file succeeded")
	}
	if got := s.Do(t, "GET", davPath("alice", "other.bin"), &alice, nil, ""); got.Status != http.StatusOK || got.Body != string(other) {
		t.Errorf("GET of an intact file: status %d, %d bytes; want 200 and its %d bytes", got.Status, len(got.Body), len(other))
	}
}

func TestReadFindingASliceDocumentShorterThanItsSliceMarksTheFileDamaged(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	film := putFile(t, s, alice, "film.mkv", randomBytes(1, 2*testSliceBytes))
	s.Telegram.TruncateDocument(film[1].channel, film[1].id, 1000)

	resp := s.Do(t, "GET", davPath("alice", "film.mkv"), &alice,
		map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", testSliceBytes, testSliceBytes+99)}, "")

	expectStatus(t, resp, http.StatusGone, "GET of a range in a slice whose document Telegram now holds only in part")
	expectDamaged(t, s, map[string]map[string]string{"/film.mkv": {"SLICES": "2", "LOST": "2"}})
}

func TestAShortReadWhoseDocumentIsWholeIsTriedAgainAndMarksNothingLost(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	data := randomBytes(1, 2*testSliceBytes)
	putFile(t, s, alice, "film.mkv", data)
	path := davPath("alice", "film.mkv")

	// Once: the read goes on.
	s.Telegram.ShortenReads(1)
	if got := s.Do(t, "GET", path, &alice, nil, ""); got.Status != http.StatusOK || got.Body != string(data) {
		t.Errorf("GET after one short read: status %d, %d bytes; want 200 and the %d written", got.Status, len(got.Body), len(data))
	}
	// Again and again: rclone is told to try again later (5xx), not that
	// the file is damaged.
	s.Telegram.ShortenReads(1000)
	expectStatus(t, s.Do(t, "GET", path, &alice, map[string]string{"Range": "bytes=0-99"}, ""), http.StatusServiceUnavailable,
		"GET while every read comes back short")
	s.Telegram.ShortenReads(0)

	expectDamaged(t, s, nil)
	if got := s.Do(t, "GET", path, &alice, nil, ""); got.Status != http.StatusOK || got.Body != string(data) {
		t.Errorf("GET once reads are whole again: status %d, %d bytes; want 200 and the %d written", got.Status, len(got.Body), len(data))
	}
}

func TestReadFindingASliceMessageGoneMarksTheFileDamaged(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	film := putFile(t, s, alice, "film.mkv", randomBytes(1, 2*testSliceBytes))
	s.Telegram.DeleteMessage(film[0].channel, film[0].id)

	expectStatus(t, s.Do(t, "GET", davPath("alice", "film.mkv"), &alice, nil, ""), http.StatusGone, "GET of a file whose slice is gone")

	expectDamaged(t, s, map[string]map[string]string{"/film.mkv": {"SLICES": "2", "LOST": "1"}})
}

func TestCheckWaitsOutAFloodWaitAndFilesStayReadableMeanwhile(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	gone := putFile(t, s, alice, "gone.bin", randomBytes(1, 1000))
	kept := randomBytes(2, 1000)
	putFile(t, s, alice, "kept.bin", kept)
	s.Telegram.DeleteMessage(gone[0].channel, gone[0].id)
	const wait = time.Second
	flooded := make(chan struct{})
	var once atomic.Bool
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error {
		if c.Method == fake.MethodGetMessages && once.CompareAndSwap(false, true) {
			close(flooded)
			return &telegram.FloodWaitError{Duration: wait}
		}
		return nil
	})
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := s.CLI(t, "check")
		done <- err
	}()
	<-flooded

	got := s.Do(t, "GET", davPath("alice", "kept.bin"), &alice, nil, "")

	if got.Status != http.StatusOK || got.Body != string(kept) {
		t.Errorf("GET while the check waits: status %d, %d bytes; want 200 and the file", got.Status, len(got.Body))
	}
	select {
	case <-done:
		t.Fatal("the check finished before the flood wait was over")
	default:
	}
	if err := <-done; err != nil {
		t.Fatalf("gramdav check: %v", err)
	}
	if d := time.Since(start); d < wait {
		t.Errorf("the check finished after %v, before the %v flood wait was over", d, wait)
	}
	expectDamaged(t, s, map[string]map[string]string{"/gone.bin": {"LOST": "1"}})
}

func TestCheckSkipsContentWhosePurgeHasBegun(t *testing.T) {
	s, alice, _ := startWithStorage(t, gramdavtest.WithPurgeInterval(20*time.Millisecond))
	old := putFile(t, s, alice, "old.bin", randomBytes(1, 1000))
	putFile(t, s, alice, "kept.bin", randomBytes(2, 1000))
	expectStatus(t, s.Do(t, "DELETE", davPath("alice", "old.bin"), &alice, nil, ""), http.StatusNoContent, "DELETE old.bin")
	// Hold the purge of old.bin inside its deletion of the messages.
	purging, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var deletes atomic.Int64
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
	// As if Telegram had carried the deletion out already.
	s.Telegram.DeleteMessage(old[0].channel, old[0].id)

	out, err := s.CLI(t, "check")

	if err != nil {
		t.Fatalf("gramdav check: %v", err)
	}
	if !strings.Contains(out, "checked 1 slice message ") || !strings.Contains(out, ": 0 lost") {
		t.Errorf("gramdav check printed %q, want it to check only kept.bin's message and find nothing lost", out)
	}
	expectDamaged(t, s, nil)
}

func TestCheckThatCannotReadAChannelFailsAndMarksNothingLost(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	putFile(t, s, alice, "a.bin", randomBytes(1, 1000))
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error {
		if c.Method == fake.MethodGetMessages {
			return &telegram.RPCError{Code: 406, Type: "CHANNEL_PRIVATE"}
		}
		return nil
	})

	out, err := s.CLI(t, "check")

	if err == nil {
		t.Error("gramdav check succeeded although no Worker could read the channel")
	}
	if !strings.Contains(out, "1 not checked") {
		t.Errorf("gramdav check printed %q, want it to tell 1 message not checked", out)
	}
	expectDamaged(t, s, nil)
}

func TestCheckRefusesToRunWhileAnotherCheckRuns(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	putFile(t, s, alice, "a.bin", randomBytes(1, 1000))
	started, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method == fake.MethodGetMessages && once.CompareAndSwap(false, true) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	first := make(chan error, 1)
	go func() {
		_, err := s.CLI(t, "check")
		first <- err
	}()
	<-started

	_, err := s.CLI(t, "check")

	close(release)
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("a second gramdav check while one runs: err = %v, want one saying a check is already running", err)
	}
	if err := <-first; err != nil {
		t.Errorf("the first gramdav check: %v", err)
	}
}

func TestCheckWhileServeRunsUsesServesTelegramSessionsAndWithoutServeItsOwn(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	gone := putFile(t, s, alice, "gone.bin", randomBytes(1, 1000))
	putFile(t, s, alice, "kept.bin", randomBytes(2, 1000))
	s.Telegram.DeleteMessage(gone[0].channel, gone[0].id)
	// How many clients use each Worker's sessions while the check asks
	// Telegram for the slice messages.
	var mu sync.Mutex
	sessions := map[string]int{}
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error {
		if c.Method == fake.MethodGetMessages {
			mu.Lock()
			sessions[c.Phone] = max(sessions[c.Phone], s.Telegram.Connections(c.Phone))
			mu.Unlock()
		}
		return nil
	})

	out, err := s.CLI(t, "check")

	if err != nil {
		t.Fatalf("gramdav check while serve runs: %v", err)
	}
	if !strings.Contains(out, "checked 2 slice messages") || !strings.Contains(out, ": 1 lost") {
		t.Errorf("gramdav check printed %q, want 2 slice messages checked and 1 lost", out)
	}
	expectDamaged(t, s, map[string]map[string]string{"/gone.bin": {"LOST": "1"}})
	mu.Lock()
	if len(sessions) == 0 {
		t.Error("the check asked Telegram for no slice message")
	}
	for phone, n := range sessions {
		if n != 1 {
			t.Errorf("while gramdav check ran, %d clients used the sessions of Worker %s; want only serve's", n, phone)
		}
	}
	clear(sessions)
	mu.Unlock()

	// Without serve, the check connects the Workers itself.
	s.Stop(t)
	out, err = s.CLI(t, "check")

	if err != nil {
		t.Fatalf("gramdav check while serve is stopped: %v", err)
	}
	if !strings.Contains(out, "checked 2 slice messages") {
		t.Errorf("gramdav check printed %q, want 2 slice messages checked", out)
	}
	mu.Lock()
	defer mu.Unlock()
	for phone, n := range sessions {
		if n != 1 {
			t.Errorf("while gramdav check ran without serve, %d clients used the sessions of Worker %s; want 1", n, phone)
		}
	}
}

func TestServeChecksAgainAndAgainAtTheConfiguredInterval(t *testing.T) {
	s, alice, _ := startWithStorage(t, gramdavtest.WithConfig(func(c *config.Config) {
		c.Integrity.Interval = config.Duration(300 * time.Millisecond)
	}))
	a := putFile(t, s, alice, "a.bin", randomBytes(1, 1000))
	b := putFile(t, s, alice, "b.bin", randomBytes(2, 1000))

	s.Telegram.DeleteMessage(a[0].channel, a[0].id)
	eventually(t, "a periodic check finds a.bin damaged", func() bool { return len(damagedRows(t, s)) == 1 })
	s.Telegram.DeleteMessage(b[0].channel, b[0].id)
	eventually(t, "a later periodic check finds b.bin damaged too", func() bool { return len(damagedRows(t, s)) == 2 })
}

func TestHealthReportsTheNumberOfDamagedFiles(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	a := putFile(t, s, alice, "a.bin", randomBytes(1, 1000))
	b := putFile(t, s, alice, "b.bin", randomBytes(2, 1000))
	putFile(t, s, alice, "c.bin", randomBytes(3, 1000))
	damagedLine := func() string {
		t.Helper()
		health := s.Do(t, "GET", "/healthz", nil, nil, "")
		expectStatus(t, health, http.StatusOK, "GET /healthz")
		for _, line := range strings.Split(health.Body, "\n") {
			if strings.HasPrefix(line, "damaged files:") {
				return line
			}
		}
		t.Fatalf("/healthz has no damaged files line:\n%s", health.Body)
		return ""
	}
	if got := damagedLine(); got != "damaged files: 0" {
		t.Errorf("before any loss /healthz says %q", got)
	}
	s.Telegram.DeleteMessage(a[0].channel, a[0].id)
	s.Telegram.DeleteMessage(b[0].channel, b[0].id)

	if _, err := s.CLI(t, "check"); err != nil {
		t.Fatalf("gramdav check: %v", err)
	}

	if got := damagedLine(); got != "damaged files: 2" {
		t.Errorf("after the check /healthz says %q, want 2 damaged files", got)
	}
}
