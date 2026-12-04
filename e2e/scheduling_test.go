package e2e

import (
	"context"
	"fmt"
	"net/http"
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

// Scheduling (spec: 限速与调度): which Worker uploads each slice, daily
// caps, and what flood waits and lost Workers do to uploads.

// postings watches the slices Telegram is posting: each SendDocument takes
// latency, and postings records how many each account had in flight at
// once.
type postings struct {
	mu        sync.Mutex
	now       map[string]int
	peak      map[string]int // most in flight at once, per phone
	peakTotal int            // most in flight at once, all accounts
	total     int
}

func watchPostings(s *gramdavtest.Server, latency time.Duration) *postings {
	p := &postings{now: map[string]int{}, peak: map[string]int{}}
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method != fake.MethodSendDocument {
			return nil
		}
		p.mu.Lock()
		p.now[c.Phone]++
		p.total++
		p.peak[c.Phone] = max(p.peak[c.Phone], p.now[c.Phone])
		sum := 0
		for _, n := range p.now {
			sum += n
		}
		p.peakTotal = max(p.peakTotal, sum)
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			p.now[c.Phone]--
			p.mu.Unlock()
		}()
		select {
		case <-time.After(latency):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	return p
}

func TestEachWorkerUploadsOneSliceAtATimeSoConcurrentUploadsGoToDifferentWorkers(t *testing.T) {
	s, _, rc := startWithStorage(t)
	posts := watchPostings(s, 300*time.Millisecond)
	files := map[string][]byte{}
	for i := range 3 {
		files[fmt.Sprintf("f%d.bin", i)] = randomBytes(uint64(i), 100<<10)
	}
	local := writeLocal(t, files)

	rc.MustRun(t, "copy", local, "alice:dir", "--transfers", "3")

	rc.MustRun(t, "check", "--download", local, "alice:dir")
	posts.mu.Lock()
	defer posts.mu.Unlock()
	for _, w := range []string{"w1", "w2"} {
		if got := posts.peak[s.Phone(w)]; got != 1 {
			t.Errorf("Worker %s posted up to %d slices at once, want 1", w, got)
		}
	}
	if posts.peakTotal != 2 {
		t.Errorf("up to %d slices were posted at once, want 2: one by each Worker", posts.peakTotal)
	}
}

// call is a Telegram call an account made.
type call struct {
	phone, method string
	at            time.Time
}

// callLog records every call to the fake Telegram.
type callLog struct {
	mu    sync.Mutex
	calls []call
}

// logCalls records every call; flood, if not nil, is asked before each
// call whether to answer it with an error instead.
func logCalls(s *gramdavtest.Server, flood func(fake.Call) error) *callLog {
	l := &callLog{}
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error {
		l.mu.Lock()
		l.calls = append(l.calls, call{c.Phone, c.Method, time.Now()})
		l.mu.Unlock()
		if flood != nil {
			return flood(c)
		}
		return nil
	})
	return l
}

// by returns the calls phone made after from.
func (l *callLog) by(phone string, from time.Time) []call {
	l.mu.Lock()
	defer l.mu.Unlock()
	var cs []call
	for _, c := range l.calls {
		if c.phone == phone && c.at.After(from) {
			cs = append(cs, c)
		}
	}
	return cs
}

// floodOnce answers the nth upload call (SaveFilePart or SendDocument) with
// flood, and records which account got it and when.
type floodOnce struct {
	n     int64
	flood error
	calls atomic.Int64
	phone atomic.Value // string
	at    atomic.Value // time.Time
}

func (f *floodOnce) intercept(c fake.Call) error {
	if c.Method != fake.MethodSaveFilePart && c.Method != fake.MethodSendDocument {
		return nil
	}
	if f.calls.Add(1) != f.n {
		return nil
	}
	f.phone.Store(c.Phone)
	f.at.Store(time.Now())
	return f.flood
}

func TestAnUploadWaitsOutAShortFloodWaitWithTheSameWorkerWhichMakesNoRequestsMeanwhile(t *testing.T) {
	// Spec: a flood wait of up to 4 minutes is waited out in place; this
	// test runs at 1/120 of that (a 2-minute wait in 1 second).
	const inPlace, wait = 2 * time.Second, time.Second
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize), gramdavtest.WithMaxInPlaceWait(inPlace))
	flood := &floodOnce{n: 20, flood: &telegram.FloodWaitError{Duration: wait}}
	calls := logCalls(s, flood.intercept)
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(1, chunkedSize)})

	rc.MustRun(t, "copy", local, "alice:media")

	rc.MustRun(t, "check", "--download", local, "alice:media")
	if got, want := messageCount(s), slicesOf(chunkedSize); got != want {
		t.Errorf("storage channels hold %d messages, want one per slice: %d", got, want)
	}
	phone, at := flood.phone.Load().(string), flood.at.Load().(time.Time)
	after := calls.by(phone, at)
	if len(after) == 0 {
		t.Fatal("the flooded Worker made no calls after the flood wait began, want it to go on uploading")
	}
	if next := after[0]; next.at.Sub(at) < wait {
		t.Errorf("the flooded Worker called %s %v after the flood wait began, before the %v were over", next.method, next.at.Sub(at), wait)
	}
}

// otherWorker is the Worker of w1 and w2 that is not behind phone.
func otherWorker(s *gramdavtest.Server, phone string) string {
	if s.Phone("w1") == phone {
		return "w2"
	}
	return "w1"
}

func TestALongFloodWaitMakesAnotherWorkerSendTheSliceAgainFromTheSpoolAtOnce(t *testing.T) {
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize))
	flood := &floodOnce{n: 20, flood: &telegram.FloodWaitError{Duration: 10 * time.Minute, Premium: true}}
	calls := logCalls(s, flood.intercept)
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(1, chunkedSize)})

	rc.MustRun(t, "copy", local, "alice:media")

	rc.MustRun(t, "check", "--download", local, "alice:media")
	if got, want := messageCount(s), slicesOf(chunkedSize); got != want {
		t.Errorf("storage channels hold %d messages, want one per slice, none twice and no orphan: %d", got, want)
	}
	phone, at := flood.phone.Load().(string), flood.at.Load().(time.Time)
	if after := calls.by(phone, at); len(after) != 0 {
		t.Errorf("the Worker flooded for 10 minutes made %d more calls since, want none", len(after))
	}
	if got := calls.by(s.Phone(otherWorker(s, phone)), at); len(got) == 0 {
		t.Error("the other Worker made no calls after the flood wait began, want it to take over the upload")
	}
}

func TestAWorkerWithSmallerSlicesThatTakesOverCutsTheSpooledSliceSmaller(t *testing.T) {
	const bigSlices, smallSlices = 3 * testSliceSize, testSliceSize
	s, _, rc := startWithStorage(t, gramdavtest.WithConfig(func(c *config.Config) {
		c.Worker.SliceSize = smallSlices
		c.Workers = map[string]config.WorkerOverride{"w1": {SliceSize: bigSlices}}
	}))
	// Each 8.1 MB slice of w1 is 16 parts and a message: the 20th upload
	// call is in w1's second slice, if w1 has it.
	flood := &floodOnce{n: 20, flood: &telegram.FloodWaitError{Duration: 10 * time.Minute, Premium: true}}
	logCalls(s, flood.intercept)
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(1, chunkedSize)})

	rc.MustRun(t, "copy", local, "alice:media")

	rc.MustRun(t, "check", "--download", local, "alice:media")
	if phone := flood.phone.Load().(string); phone != s.Phone("w1") {
		t.Fatalf("the flood wait hit %s, want w1, which has the larger slices", otherWorker(s, phone))
	}
	// The spool cuts slices of w1's size; w2's pieces are a third of that.
	spooled := (chunkedSize + 3*testSliceBytes - 1) / (3 * testSliceBytes)
	var big, small int
	for _, m := range storedMessages(s) {
		switch {
		case len(m) > smallSlices:
			big++
		default:
			small++
		}
	}
	if big < 1 || small <= spooled-big || big+small >= 3*spooled {
		t.Errorf("storage channels hold %d messages larger than w2's slices and %d smaller, want w1's slices before the flood wait and the rest of the %d spooled slices cut in three by w2",
			big, small, spooled)
	}
}

func TestSlicesWaitForABusyWorkerUnderItsDailyCapAndGoToACappedOneOnlyWhenNoneIsLeft(t *testing.T) {
	s, alice, rc := startWithStorage(t, gramdavtest.WithConfig(func(c *config.Config) {
		c.Workers = map[string]config.WorkerOverride{"w1": {DailyCap: 1}}
	}))
	// The first file goes to w1, the first Worker by name, and takes it over
	// its cap.
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "first.bin"), &alice, nil, "first"), http.StatusCreated, "PUT first.bin")
	from := time.Now()
	var floodNext atomic.Bool
	calls := logCalls(s, func(c fake.Call) error {
		if isUpload(c) && c.Phone == s.Phone("w2") && floodNext.CompareAndSwap(true, false) {
			return &telegram.FloodWaitError{Duration: 10 * time.Minute}
		}
		return nil
	})
	watchPostings(s, 200*time.Millisecond)
	files := map[string][]byte{}
	for i := range 3 {
		files[fmt.Sprintf("f%d.bin", i)] = randomBytes(uint64(i), 100<<10)
	}
	local := writeLocal(t, files)

	rc.MustRun(t, "copy", local, "alice:dir", "--transfers", "3")

	rc.MustRun(t, "check", "--download", local, "alice:dir")
	for _, c := range calls.by(s.Phone("w1"), from) {
		if c.method == fake.MethodSaveFilePart || c.method == fake.MethodSendDocument {
			t.Errorf("w1, over its daily cap, was asked to %s while w2, under it, was only busy", c.method)
			break
		}
	}

	// Once w2 must wait 10 minutes, w1 takes the slices, over its cap.
	floodNext.Store(true)
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "last.bin"), &alice, nil, "last"), http.StatusCreated,
		"PUT while the only Worker under its daily cap is flood-waited")
	if floodNext.Load() {
		t.Error("w2 was not asked to upload last.bin, want it to get the slice first")
	}
}

func TestOnceEveryWorkerReachedItsDailyCapNewChunkedUploadsGet503WhilePlainPutsGoOnAndCount(t *testing.T) {
	const zone = "Asia/Shanghai" // UTC+8: its midnight is not UTC's
	s, alice, rc := startWithStorage(t, gramdavtest.WithConfig(func(c *config.Config) {
		c.Worker.DailyCap = 1 << 20
		c.Worker.DailyCapTimezone = zone
	}))
	// Start ten minutes before midnight in that zone, which is 16:00 UTC.
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	now := s.Clock.Now().In(loc)
	midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, loc)
	s.Clock.Advance(midnight.Add(-10 * time.Minute).Sub(now))
	mkcol := func(name string) int {
		return s.Do(t, "MKCOL", uploadPath("alice", name, ""), &alice, nil, "").Status
	}

	// Each plain PUT takes a Worker over its cap: the second goes to the
	// Worker still under it.
	old := randomBytes(1, 3<<19)
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "a.bin"), &alice, nil, string(old)), http.StatusCreated, "first PUT")
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "b.bin"), &alice, nil, string(randomBytes(2, 3<<19))), http.StatusCreated, "second PUT")

	if got := mkcol("capped"); got != http.StatusServiceUnavailable {
		t.Errorf("MKCOL once every Worker is over its daily cap: status %d, want 503", got)
	}
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "c.bin"), &alice, nil, "small"), http.StatusCreated, "PUT over the cap")
	// rclone overwriting a.bin with a large file gets the 503 too, and
	// a.bin keeps its content.
	if _, err := rc.Run("copy", writeLocal(t, map[string][]byte{"a.bin": randomBytes(3, chunkedSize)}), "alice:"); err == nil {
		t.Error("rclone uploaded a large file in chunks although every Worker is over its daily cap")
	}
	if got := s.Do(t, "GET", davPath("alice", "a.bin"), &alice, nil, ""); got.Body != string(old) {
		t.Errorf("after the refused upload, GET a.bin returns %d bytes, want the old %d", len(got.Body), len(old))
	}

	s.Clock.Advance(20 * time.Minute) // past midnight there, still 16:10 UTC
	if got := mkcol("next-day"); got != http.StatusCreated {
		t.Errorf("MKCOL after midnight in %s: status %d, want 201", zone, got)
	}
}

func isUpload(c fake.Call) bool {
	return c.Method == fake.MethodSaveFilePart || c.Method == fake.MethodSendDocument
}

func TestWhileEveryWorkerIsFloodWaitedRcloneRetriesUntilItsUploadsSucceed(t *testing.T) {
	// Each Worker is told to wait at its first upload call, longer than an
	// upload waits in place but shorter than rclone keeps retrying.
	const wait = 1500 * time.Millisecond
	var retry atomic.Int64 // 503 and 423 answers
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize),
		gramdavtest.WithClientWait(300*time.Millisecond), gramdavtest.WithMaxInPlaceWait(100*time.Millisecond),
		gramdavtest.WithMiddleware(countStatuses(func(r *http.Request) bool { return r.Method == "PUT" || r.Method == "MOVE" },
			func(status int) {
				if status == http.StatusServiceUnavailable || status == http.StatusLocked {
					retry.Add(1)
				}
			})))
	var (
		mu      sync.Mutex
		flooded = map[string]time.Time{}
	)
	logCalls(s, func(c fake.Call) error {
		mu.Lock()
		defer mu.Unlock()
		if !isUpload(c) || !flooded[c.Phone].IsZero() {
			return nil
		}
		flooded[c.Phone] = time.Now()
		return &telegram.FloodWaitError{Duration: wait}
	})
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(1, chunkedSize), "small.bin": randomBytes(2, 100<<10)})

	rc.MustRun(t, "copy", local, "alice:media", "--low-level-retries", "20")

	rc.MustRun(t, "check", "--download", local, "alice:media")
	if got, want := messageCount(s), slicesOf(chunkedSize)+1; got != want {
		t.Errorf("storage channels hold %d messages, want one per slice: %d", got, want)
	}
	if len(flooded) != 2 {
		t.Fatalf("%d Workers were flood-waited, want both", len(flooded))
	}
	if retry.Load() == 0 {
		t.Error("no PUT or MOVE was answered 503 or 423 while every Worker waited, want rclone to retry")
	}
}

func TestAnUploadDuringWhichAWorkerIsLostSucceedsWithTheOtherWorker(t *testing.T) {
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize))
	var (
		calls atomic.Int64
		lost  atomic.Value // phone
	)
	// Telegram revokes the session of the Worker making the 20th upload
	// call, in the middle of a slice.
	logCalls(s, func(c fake.Call) error {
		if isUpload(c) && calls.Add(1) == 20 {
			lost.Store(c.Phone)
			s.Telegram.RevokeSessions(c.Phone)
		}
		return nil
	})
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(1, chunkedSize)})

	rc.MustRun(t, "copy", local, "alice:media")

	rc.MustRun(t, "check", "--download", local, "alice:media")
	if got, want := messageCount(s), slicesOf(chunkedSize); got != want {
		t.Errorf("storage channels hold %d messages, want one per slice: %d", got, want)
	}
	name := otherWorker(s, s.Phone(otherWorker(s, lost.Load().(string)))) // the lost one
	if row := listRow(t, s, "worker", name); !strings.HasPrefix(row["STATUS"], "disabled") {
		t.Errorf("Worker %s, whose session was revoked, has status %q, want disabled", name, row["STATUS"])
	}
}

func TestAWorkerFloodWaitedByAnUploadGetsNoTaskFromThePurgeOrTheIntegrityCheck(t *testing.T) {
	s, alice, _ := startWithStorage(t, gramdavtest.WithPurgeInterval(20*time.Millisecond),
		gramdavtest.WithConfig(func(c *config.Config) { c.Integrity.Interval = config.Duration(300 * time.Millisecond) }))
	putFile(t, s, alice, "old.bin", randomBytes(1, 1000))
	kept := putFile(t, s, alice, "kept.bin", randomBytes(2, 1000))
	var (
		floodNext atomic.Bool
		flooded   atomic.Value // phone
	)
	calls := logCalls(s, func(c fake.Call) error {
		if isUpload(c) && floodNext.CompareAndSwap(true, false) {
			flooded.Store(c.Phone)
			return &telegram.FloodWaitError{Duration: 10 * time.Minute}
		}
		return nil
	})
	floodNext.Store(true)
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "new.bin"), &alice, nil, "new"), http.StatusCreated,
		"PUT whose first Worker is told to wait 10 minutes")
	at := time.Now()

	// The purge deletes old.bin's message, and the periodic check finds
	// kept.bin's gone.
	expectStatus(t, s.Do(t, "DELETE", davPath("alice", "old.bin"), &alice, nil, ""), http.StatusNoContent, "DELETE old.bin")
	s.Clock.Advance(retention + time.Minute)
	s.Telegram.DeleteMessage(kept[0].channel, kept[0].id)

	eventually(t, "the purge deletes old.bin's message", func() bool { return messageCount(s) == 1 }) // new.bin's
	eventually(t, "a periodic check finds kept.bin damaged", func() bool { return len(damagedRows(t, s)) == 1 })
	for _, c := range calls.by(flooded.Load().(string), at) {
		t.Errorf("the flood-waited Worker was asked to %s %v into its 10-minute wait", c.method, c.at.Sub(at).Round(time.Millisecond))
	}
}

func TestAPlainPutWhoseWorkerMustWaitLongerThanInPlaceIsSentAgainFromTheSpoolByAnotherWorker(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	path := davPath("alice", "a.bin")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, "old content"), http.StatusCreated, "PUT old content")
	// Three slices of seven upload calls each: the tenth is in the second.
	flood := &floodOnce{n: 10, flood: &telegram.FloodWaitError{Duration: 10 * time.Minute, Premium: true}}
	calls := logCalls(s, flood.intercept)
	data := randomBytes(1, 2*testSliceBytes+5)

	resp := s.Do(t, "PUT", path, &alice, nil, string(data))

	// A failed PUT would make rclone delete the file it overwrites.
	expectStatus(t, resp, http.StatusNoContent, "PUT overwriting a file while its Worker is told to wait 10 minutes")
	if got := s.Do(t, "GET", path, &alice, nil, ""); got.Body != string(data) {
		t.Errorf("GET returns %d bytes, want the %d written", len(got.Body), len(data))
	}
	if got, want := messageCount(s), 1+slicesOf(len(data)); got != want {
		t.Errorf("storage channels hold %d messages, want the old content's and one per slice, none twice and no orphan: %d", got, want)
	}
	phone, at := flood.phone.Load().(string), flood.at.Load().(time.Time)
	resent := calls.by(s.Phone(otherWorker(s, phone)), at)
	if len(resent) == 0 {
		t.Fatal("the other Worker made no calls after the flood wait began, want it to send the slice again")
	}
	// Parts of the slice sent in parallel with the one that got the flood
	// wait may still go out; nothing may once the other Worker took over.
	if after := calls.by(phone, resent[0].at); len(after) != 0 {
		t.Errorf("the Worker flooded for 10 minutes made %d more calls since the other took the slice over, want none", len(after))
	}
}

func TestAPlainPutDuringWhichAWorkerIsLostSucceedsWithTheOtherWorker(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	var calls atomic.Int64
	logCalls(s, func(c fake.Call) error {
		if isUpload(c) && calls.Add(1) == 10 {
			s.Telegram.RevokeSessions(c.Phone)
		}
		return nil
	})
	data := randomBytes(2, 2*testSliceBytes+5)

	resp := s.Do(t, "PUT", davPath("alice", "a.bin"), &alice, nil, string(data))

	expectStatus(t, resp, http.StatusCreated, "PUT during which a Worker's session is revoked")
	if got := s.Do(t, "GET", davPath("alice", "a.bin"), &alice, nil, ""); got.Body != string(data) {
		t.Errorf("GET returns %d bytes, want the %d written", len(got.Body), len(data))
	}
	if got, want := messageCount(s), slicesOf(len(data)); got != want {
		t.Errorf("storage channels hold %d messages, want one per slice: %d", got, want)
	}
}
