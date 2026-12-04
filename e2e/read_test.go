package e2e

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gramdav/internal/config"
	"gramdav/internal/gramdavtest"
	"gramdav/internal/telegram"
	"gramdav/internal/telegram/fake"
)

// Reading (spec: 读取): read-ahead, resending slow block requests, switching
// Workers on flood waits, and multi-Worker reads.

// withRead changes the [read] config.
func withRead(f func(*config.Read)) gramdavtest.Option {
	return gramdavtest.WithConfig(func(c *config.Config) { f(&c.Read) })
}

// timedGet GETs path and reads the whole body, recording the longest time
// the body stood still between two reads (from the response headers on).
func timedGet(t *testing.T, s *gramdavtest.Server, cred gramdavtest.Credential, path string) (body []byte, longestStall time.Duration) {
	t.Helper()
	req, err := http.NewRequest("GET", s.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(cred.Name, cred.Password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", path, resp.StatusCode)
	}
	buf := make([]byte, 32<<10)
	last := time.Now()
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			longestStall = max(longestStall, time.Since(last))
			last = time.Now()
			body = append(body, buf[:n]...)
		}
		if err == io.EOF {
			return body, longestStall
		}
		if err != nil {
			t.Fatalf("GET %s: read body after %d bytes: %v", path, len(body), err)
		}
	}
}

// slowEveryNth makes every nth block request (GetFile) take d, as about one
// in ten does on Telegram (prototype-results.md: 18–31 s at worst).
func slowEveryNth(s *gramdavtest.Server, n int64, d time.Duration) {
	var calls atomic.Int64
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method != fake.MethodGetFile || calls.Add(1)%n != 0 {
			return nil
		}
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

func TestASlowBlockRequestIsSentAgainSoASequentialReadStallsForAboutTheResendThresholdNotTheDelay(t *testing.T) {
	const resendAfter = 500 * time.Millisecond
	s, alice, _ := startWithStorage(t, withRead(func(r *config.Read) { r.ResendAfter = config.Duration(resendAfter) }))
	data := randomBytes(1, 30<<20+12345) // 31 blocks of 1 MiB
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	slowEveryNth(s, 10, 20*time.Second)

	start := time.Now()
	body, stall := timedGet(t, s, alice, path)

	if !bytes.Equal(body, data) {
		t.Fatalf("read %d bytes that differ from the %d written", len(body), len(data))
	}
	if stall > 4*resendAfter {
		t.Errorf("the read stood still for up to %v, want about the resend threshold %v, not the 20 s a slow request takes", stall, resendAfter)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the read took %v", took)
	}
}

// floodAccount answers the nth block request with a flood wait of d, and
// every later request of that account too, as Telegram does while an
// account waits. It records the account and when its wait began.
type floodAccount struct {
	n     int64
	d     time.Duration
	calls atomic.Int64
	phone atomic.Value // string
	at    atomic.Value // time.Time
}

func (f *floodAccount) intercept(c fake.Call) error {
	if c.Method != fake.MethodGetFile && c.Method != fake.MethodGetMessages {
		return nil
	}
	if p, _ := f.phone.Load().(string); p == c.Phone {
		return &telegram.FloodWaitError{Duration: f.d, Premium: true}
	}
	if c.Method == fake.MethodGetFile && f.calls.Add(1) == f.n {
		f.at.Store(time.Now())
		f.phone.Store(c.Phone)
		return &telegram.FloodWaitError{Duration: f.d, Premium: true}
	}
	return nil
}

func TestAReadWhoseWorkerIsFloodWaitedGoesOnAtOnceWithAnotherWorker(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	data := randomBytes(2, 20<<20+777)
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	flood := &floodAccount{n: 10, d: 10 * time.Minute}
	calls := logCalls(s, flood.intercept)

	start := time.Now()
	status, body, err := get(t, s, alice, path, nil)

	if status != http.StatusOK || err != nil || !bytes.Equal(body, data) {
		t.Fatalf("GET: status %d, %d bytes (equal to those written: %v), read error %v; want 200 and the file",
			status, len(body), bytes.Equal(body, data), err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the read took %v, want it to go on at once", took)
	}
	phone, at := flood.phone.Load().(string), flood.at.Load().(time.Time)
	if got := calls.by(s.Phone(otherWorker(s, phone)), at); len(got) == 0 {
		t.Error("the other Worker made no calls after the flood wait began, want it to take over the read")
	}
	// Requests already on their way when the flood wait came may still
	// go out; nothing after that.
	if got := calls.by(phone, at); len(got) > 8 {
		t.Errorf("the flood-waited Worker made %d calls after its flood wait began, want only those already on their way", len(got))
	}
}

// floodReadsAfter answers every read request (GetFile, GetMessages) after
// the first n block requests with a flood wait of d.
func floodReadsAfter(s *gramdavtest.Server, n int64, d time.Duration) {
	var blocks atomic.Int64
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error {
		switch {
		case c.Method == fake.MethodGetFile && blocks.Add(1) <= n:
		case c.Method == fake.MethodGetMessages && blocks.Load() < n:
		case c.Method == fake.MethodGetFile || c.Method == fake.MethodGetMessages:
			return &telegram.FloodWaitError{Duration: d}
		}
		return nil
	})
}

func TestAReadWhileEveryWorkerMustWaitLongerThanFourMinutesGets503BeforeItsHeaders(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(randomBytes(3, 3<<20))), http.StatusCreated, "PUT")
	floodReadsAfter(s, 0, 10*time.Minute)

	resp := s.Do(t, "GET", path, &alice, nil, "")

	expectStatus(t, resp, http.StatusServiceUnavailable, "GET while every Worker waits 10 minutes")
	if resp.Header.Get("Retry-After") == "" {
		t.Error("the 503 has no Retry-After")
	}
}

func TestAReadInTransferWhenEveryWorkerMustWaitLongerThanFourMinutesBreaksTheConnection(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	data := randomBytes(4, 20<<20)
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	floodReadsAfter(s, 12, 10*time.Minute)

	status, body, err := get(t, s, alice, path, nil)

	if status != http.StatusOK || err == nil || len(body) >= len(data) || !bytes.Equal(body, data[:len(body)]) {
		t.Errorf("GET: status %d, %d of %d bytes, read error %v; want 200, then the first bytes of the file and a broken connection",
			status, len(body), len(data), err)
	}
}

// floodEachWorkerOnceAfter answers the first block request of each account
// after the first n block requests with a flood wait of d.
func floodEachWorkerOnceAfter(s *gramdavtest.Server, n int64, d time.Duration) {
	var blocks atomic.Int64
	var flooded sync.Map
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error {
		if c.Method != fake.MethodGetFile || blocks.Add(1) <= n {
			return nil
		}
		if _, again := flooded.LoadOrStore(c.Phone, true); again {
			return nil
		}
		return &telegram.FloodWaitError{Duration: d}
	})
}

func TestAReadWhileEveryWorkerMustWaitBrieflyWaitsInPlaceAndGoesOn(t *testing.T) {
	// Spec: flood waits of up to 4 minutes are waited out in place; this
	// test runs at 1/120 of that (a 1-second wait, waited out up to 2).
	const wait = time.Second
	s, alice, _ := startWithStorage(t, gramdavtest.WithMaxInPlaceWait(2*wait))
	data := randomBytes(6, 20<<20)
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	floodEachWorkerOnceAfter(s, 12, wait)

	start := time.Now()
	status, body, err := get(t, s, alice, path, nil)

	if status != http.StatusOK || err != nil || !bytes.Equal(body, data) {
		t.Fatalf("GET: status %d, %d bytes (equal to those written: %v), read error %v; want 200 and the file",
			status, len(body), bytes.Equal(body, data), err)
	}
	if took := time.Since(start); took < wait {
		t.Errorf("the read took %v, less than the flood wait of %v", took, wait)
	}
}

func TestRcloneReadsAFileToTheEndAfterEveryWorkerWasFloodWaitedTooLongMidway(t *testing.T) {
	// Spec: flood waits longer than 4 minutes break off a read; this test
	// runs at 1/240 of that (the read breaks off at waits over 1 second).
	var gets atomic.Int64
	s, _, rc := startWithStorage(t, gramdavtest.WithMaxInPlaceWait(time.Second),
		gramdavtest.WithMiddleware(countStatuses(func(r *http.Request) bool { return r.Method == "GET" }, func(int) { gets.Add(1) })))
	data := randomBytes(5, 20<<20)
	local := writeLocal(t, map[string][]byte{"film.mkv": data})
	rc.MustRun(t, "copy", local, "alice:media")
	floodEachWorkerOnceAfter(s, 12, 2*time.Second)

	back := t.TempDir()
	rc.MustRun(t, "copy", "alice:media", back, "--low-level-retries", "10") // rclone's default

	if got, err := os.ReadFile(filepath.Join(back, "film.mkv")); err != nil || !bytes.Equal(got, data) {
		t.Errorf("rclone read %d bytes (equal to those written: %v), error %v; want the file", len(got), bytes.Equal(got, data), err)
	}
	if gets.Load() < 2 {
		t.Errorf("rclone sent %d GETs, want the first broken off and the file read again", gets.Load())
	}
}
