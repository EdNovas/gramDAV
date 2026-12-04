package e2e

import (
	"bytes"
	"context"
	"fmt"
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

// blockRequests watches block requests (GetFile): each is held up by hold
// (latency, say), and blockRequests records how many each Worker had in
// flight at once.
type blockRequests struct {
	mu   sync.Mutex
	now  map[string]int
	peak map[string]int // most in flight at once, per phone
}

func watchBlockRequests(s *gramdavtest.Server, hold func(context.Context) error) *blockRequests {
	b := &blockRequests{now: map[string]int{}, peak: map[string]int{}}
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method != fake.MethodGetFile {
			return nil
		}
		b.mu.Lock()
		b.now[c.Phone]++
		b.peak[c.Phone] = max(b.peak[c.Phone], b.now[c.Phone])
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			b.now[c.Phone]--
			b.mu.Unlock()
		}()
		return hold(ctx)
	})
	return b
}

// latency holds a request up for d, or until it is cancelled.
func latency(d time.Duration) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// phones returns the phones of the Workers that have block requests in
// flight now.
func (b *blockRequests) phones() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ps []string
	for p, n := range b.now {
		if n > 0 {
			ps = append(ps, p)
		}
	}
	return ps
}

// inFlight is the number of block requests in flight now.
func (b *blockRequests) inFlight() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, k := range b.now {
		n += k
	}
	return n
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

// floodWorker answers the nth block request with a flood wait of d, and
// every later request of that Worker too, as Telegram does while a Worker
// waits. It records the Worker's phone and when its wait began.
type floodWorker struct {
	n     int64
	d     time.Duration
	calls atomic.Int64
	phone atomic.Value // string
	at    atomic.Value // time.Time
}

func (f *floodWorker) intercept(c fake.Call) error {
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
	flood := &floodWorker{n: 10, d: 10 * time.Minute}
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

// floodEachWorkerOnceAfter answers the first block request of each Worker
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

func TestWithMultiWorkerReadsBothWorkersFetchBlocksOfOneReadAndWithoutThemOnlyOne(t *testing.T) {
	for _, multi := range []bool{true, false} {
		t.Run(fmt.Sprintf("multi_worker=%v", multi), func(t *testing.T) {
			s, alice, _ := startWithStorage(t, withRead(func(r *config.Read) { r.MultiWorker = multi }))
			data := randomBytes(10, 20<<20)
			path := davPath("alice", "film.mkv")
			expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
			blocks := watchBlockRequests(s, latency(20*time.Millisecond))

			if status, body, err := get(t, s, alice, path, nil); status != http.StatusOK || err != nil || !bytes.Equal(body, data) {
				t.Fatalf("GET: status %d, %d bytes, read error %v; want 200 and the file", status, len(body), err)
			}

			blocks.mu.Lock()
			defer blocks.mu.Unlock()
			readers := len(blocks.peak)
			if want := map[bool]int{true: 2, false: 1}[multi]; readers != want {
				t.Errorf("%d Workers fetched blocks of the read, want %d", readers, want)
			}
		})
	}
}

func TestWithMultiWorkerReadsASlowBlockRequestIsSentAgainWithTheOtherWorker(t *testing.T) {
	const resendAfter = 300 * time.Millisecond
	s, alice, _ := startWithStorage(t, withRead(func(r *config.Read) {
		r.MultiWorker, r.ResendAfter = true, config.Duration(resendAfter)
	}))
	data := randomBytes(11, 20<<20)
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	// Every block request of w1 takes 20 seconds: only resends with w2
	// get its blocks quickly.
	slowPhone := s.Phone("w1")
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method != fake.MethodGetFile || c.Phone != slowPhone {
			return nil
		}
		return latency(20 * time.Second)(ctx)
	})

	start := time.Now()
	body, stall := timedGet(t, s, alice, path)

	if !bytes.Equal(body, data) {
		t.Fatalf("read %d bytes that differ from the %d written", len(body), len(data))
	}
	if stall > 4*resendAfter {
		t.Errorf("the read stood still for up to %v, want about the resend threshold %v", stall, resendAfter)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the read took %v", took)
	}
}

func TestAWorkerFetchesBlocksOverAtMostItsDownloadConnectionsAtOnce(t *testing.T) {
	s, alice, _ := startWithStorage(t, gramdavtest.WithConfig(func(c *config.Config) { c.Worker.DownloadConnections = 2 }))
	data := randomBytes(12, 20<<20)
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	blocks := watchBlockRequests(s, latency(50*time.Millisecond))

	if status, body, err := get(t, s, alice, path, nil); status != http.StatusOK || err != nil || !bytes.Equal(body, data) {
		t.Fatalf("GET: status %d, %d bytes, read error %v; want 200 and the file", status, len(body), err)
	}

	blocks.mu.Lock()
	defer blocks.mu.Unlock()
	for phone, peak := range blocks.peak {
		if peak > 2 {
			t.Errorf("Worker %s had %d block requests in flight at once, want at most its 2 download connections", phone, peak)
		}
	}
}

func TestEachWorkerServesAtMostItsReadStreamsAtOnceAndFurtherReadsQueue(t *testing.T) {
	// One stream per Worker, one block at a time per stream: a Worker
	// serving two streams would have two block requests in flight.
	s, alice, _ := startWithStorage(t,
		gramdavtest.WithConfig(func(c *config.Config) { c.Worker.ReadStreams = 1 }),
		withRead(func(r *config.Read) { r.ReadAhead = 1 }))
	data := randomBytes(7, 5<<20)
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	blocks := watchBlockRequests(s, latency(100*time.Millisecond))

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if status, body, err := get(t, s, alice, path, nil); status != http.StatusOK || err != nil || !bytes.Equal(body, data) {
				t.Errorf("GET: status %d, %d bytes (equal to those written: %v), read error %v; want 200 and the file",
					status, len(body), bytes.Equal(body, data), err)
			}
		})
	}
	wg.Wait()

	blocks.mu.Lock()
	defer blocks.mu.Unlock()
	for _, w := range []string{"w1", "w2"} {
		if got := blocks.peak[s.Phone(w)]; got != 1 {
			t.Errorf("Worker %s had up to %d block requests in flight, want 1: one read stream", w, got)
		}
	}
}

func TestAReadThatFindsEveryWorkerServingItsReadStreamsGets503AfterWaiting(t *testing.T) {
	// Spec: a new read stream waits up to 4 minutes; this test waits 0.5 s.
	const wait = 500 * time.Millisecond
	s, alice, _ := startWithStorage(t, gramdavtest.WithClientWait(wait),
		gramdavtest.WithConfig(func(c *config.Config) { c.Worker.ReadStreams = 1 }))
	data := randomBytes(8, 3<<20)
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	// Block requests take until the test lets them go.
	release := make(chan struct{})
	blocks := watchBlockRequests(s, func(ctx context.Context) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if status, body, err := get(t, s, alice, path, nil); status != http.StatusOK || err != nil || !bytes.Equal(body, data) {
				t.Errorf("a GET that got a Worker: status %d, %d bytes, read error %v; want 200 and the file", status, len(body), err)
			}
		})
	}
	eventually(t, "each Worker serves a read", func() bool { return len(blocks.phones()) == 2 })

	start := time.Now()
	resp := s.Do(t, "GET", path, &alice, nil, "")

	expectStatus(t, resp, http.StatusServiceUnavailable, "GET while every Worker serves a read")
	if took := time.Since(start); took < wait {
		t.Errorf("the GET was answered after %v, want it to wait %v for a Worker first", took, wait)
	}
	close(release)
	wg.Wait()
}

func TestAClientThatGoesAwayMidReadLeavesNoBlockRequestInFlightAndFreesItsWorker(t *testing.T) {
	s := gramdavtest.Start(t, gramdavtest.WithWorkers("w1"), gramdavtest.WithClientWait(500*time.Millisecond),
		gramdavtest.WithConfig(func(c *config.Config) { c.Worker.ReadStreams = 1 }))
	alice := s.AddCredential(t, "alice", false)
	data := randomBytes(9, 40<<20)
	path := davPath("alice", "film.mkv")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	// Once slow is set, block requests take a minute.
	var slow atomic.Bool
	blocks := watchBlockRequests(s, func(ctx context.Context) error {
		if !slow.Load() {
			return nil
		}
		return latency(time.Minute)(ctx)
	})
	req, err := http.NewRequest("GET", s.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(alice.Name, alice.Password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	slow.Store(true)
	go io.Copy(io.Discard, resp.Body) // reads on until the read waits for Telegram
	eventually(t, "the read waits for slow block requests", func() bool { return len(blocks.phones()) == 1 })

	resp.Body.Close() // before the end: the client goes away

	eventually(t, "no block request is in flight", func() bool { return len(blocks.phones()) == 0 })
	slow.Store(false)
	if status, body, err := get(t, s, alice, path, nil); status != http.StatusOK || err != nil || !bytes.Equal(body, data) {
		t.Errorf("a later GET: status %d, %d bytes, read error %v; want the Worker free and 200 with the file", status, len(body), err)
	}
}
