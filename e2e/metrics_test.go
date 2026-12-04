package e2e

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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

// scraped is one scrape of /metrics: every sample's value by its series,
// written as name{label="value",...} with the labels sorted by name.
type scraped struct {
	values map[string]float64
	// types maps each metric family to its TYPE.
	types map[string]string
}

var (
	metricName  = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	sampleLine  = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})? (\S+)$`)
	labelPair   = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)",?`)
	metricTypes = []string{"counter", "gauge", "histogram"}
)

// scrape fetches /metrics and parses it as the Prometheus text format,
// failing the test on anything malformed: a sample without HELP and TYPE
// before it, a repeated series, an unparsable value or label.
func scrape(t *testing.T, s *gramdavtest.Server) scraped {
	t.Helper()
	r := s.Do(t, "GET", "/metrics", nil, nil, "")
	expectStatus(t, r, http.StatusOK, "GET /metrics")
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("GET /metrics: Content-Type %q, want the Prometheus text format", ct)
	}
	m := scraped{values: map[string]float64{}, types: map[string]string{}}
	help := map[string]bool{}
	for _, line := range strings.Split(r.Body, "\n") {
		switch {
		case line == "":
		case strings.HasPrefix(line, "# HELP "):
			name, text, _ := strings.Cut(strings.TrimPrefix(line, "# HELP "), " ")
			if !metricName.MatchString(name) || text == "" || help[name] {
				t.Fatalf("/metrics: bad or repeated HELP line %q", line)
			}
			help[name] = true
		case strings.HasPrefix(line, "# TYPE "):
			name, typ, _ := strings.Cut(strings.TrimPrefix(line, "# TYPE "), " ")
			if !metricName.MatchString(name) || !slices.Contains(metricTypes, typ) || m.types[name] != "" {
				t.Fatalf("/metrics: bad or repeated TYPE line %q", line)
			}
			if !help[name] {
				t.Fatalf("/metrics: %s has a TYPE but no HELP before it", name)
			}
			m.types[name] = typ
		case strings.HasPrefix(line, "#"):
		default:
			sm := sampleLine.FindStringSubmatch(line)
			if sm == nil {
				t.Fatalf("/metrics: malformed sample line %q", line)
			}
			name, labels, value := sm[1], sm[2], sm[3]
			family := name
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				if base, ok := strings.CutSuffix(name, suffix); ok && m.types[base] == "histogram" {
					family = base
				}
			}
			if m.types[family] == "" {
				t.Fatalf("/metrics: sample %q comes before the TYPE of its family", line)
			}
			var pairs []string
			for labels != "" {
				lm := labelPair.FindStringSubmatch(labels)
				if lm == nil {
					t.Fatalf("/metrics: malformed labels in %q", line)
				}
				v, err := strconv.Unquote(`"` + lm[2] + `"`)
				if err != nil {
					t.Fatalf("/metrics: label value in %q: %v", line, err)
				}
				pairs = append(pairs, lm[1], v)
				labels = labels[len(lm[0]):]
			}
			f, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatalf("/metrics: value of %q: %v", line, err)
			}
			key := series(name, pairs...)
			if _, dup := m.values[key]; dup {
				t.Fatalf("/metrics: series %s appears twice", key)
			}
			m.values[key] = f
		}
	}
	return m
}

// series is the key of a series in scraped.values; labels are name, value
// pairs in any order.
func series(name string, labels ...string) string {
	var pairs []string
	for i := 0; i+1 < len(labels); i += 2 {
		pairs = append(pairs, labels[i]+"="+strconv.Quote(labels[i+1]))
	}
	if len(pairs) == 0 {
		return name
	}
	slices.Sort(pairs)
	return name + "{" + strings.Join(pairs, ",") + "}"
}

// value returns the value of a series, and whether it was there.
func (m scraped) value(name string, labels ...string) (float64, bool) {
	v, ok := m.values[series(name, labels...)]
	return v, ok
}

// expectMetric checks that a series is there with the value want.
func expectMetric(t *testing.T, m scraped, want float64, name string, labels ...string) {
	t.Helper()
	got, ok := m.value(name, labels...)
	if !ok {
		t.Errorf("/metrics has no series %s", series(name, labels...))
		return
	}
	if got != want {
		t.Errorf("/metrics: %s = %v, want %v", series(name, labels...), got, want)
	}
}

func TestMetricsReportTheStateOfEachWorker(t *testing.T) {
	s := gramdavtest.Start(t, gramdavtest.WithWorkers("w1", "w2"), gramdavtest.WithWorkerRefresh(10*time.Millisecond))

	m := scrape(t, s)
	for _, w := range []string{"w1", "w2"} {
		expectMetric(t, m, 1, "gramdav_worker_state", "worker", w, "state", "connected")
		expectMetric(t, m, 0, "gramdav_worker_state", "worker", w, "state", "disconnected")
		expectMetric(t, m, 0, "gramdav_worker_state", "worker", w, "state", "disabled")
	}
	expectMetric(t, m, 2, "gramdav_workers_connected")

	s.Telegram.RevokeSessions(s.Phone("w2"))
	eventually(t, "/metrics reports w2 disabled", func() bool {
		v, ok := scrape(t, s).value("gramdav_worker_state", "worker", "w2", "state", "disabled")
		return ok && v == 1
	})
	m = scrape(t, s)
	expectMetric(t, m, 0, "gramdav_worker_state", "worker", "w2", "state", "connected")
	expectMetric(t, m, 1, "gramdav_worker_state", "worker", "w1", "state", "connected")
	expectMetric(t, m, 1, "gramdav_workers_connected")
}

// sumOver adds up the series name{worker=w} of the Workers ws.
func (m scraped) sumOver(t *testing.T, name string, ws ...string) float64 {
	t.Helper()
	var sum float64
	for _, w := range ws {
		v, ok := m.value(name, "worker", w)
		if !ok {
			t.Errorf("/metrics has no series %s", series(name, "worker", w))
		}
		sum += v
	}
	return sum
}

// storedBytes is the size of every message in the fake storage channels:
// what Telegram holds, encryption overhead included.
func storedBytes(s *gramdavtest.Server) float64 {
	var n int
	for _, m := range storedMessages(s) {
		n += len(m)
	}
	return float64(n)
}

func TestMetricsCountWhatEachWorkerUploadedTodayAgainstItsDailyCapAndEveryByteTransferred(t *testing.T) {
	s, alice, _ := startWithStorage(t, gramdavtest.WithConfig(func(c *config.Config) {
		c.Worker.DailyCap = 50 << 30
		c.Workers = map[string]config.WorkerOverride{"w2": {DailyCap: 7 << 30}}
	}))
	m := scrape(t, s)
	expectMetric(t, m, 50<<30, "gramdav_worker_daily_cap_bytes", "worker", "w1")
	expectMetric(t, m, 7<<30, "gramdav_worker_daily_cap_bytes", "worker", "w2")
	for _, name := range []string{"gramdav_worker_uploaded_today_bytes", "gramdav_worker_uploaded_bytes_total", "gramdav_worker_downloaded_bytes_total"} {
		if got := m.sumOver(t, name, "w1", "w2"); got != 0 {
			t.Errorf("before any transfer, %s adds up to %v", name, got)
		}
	}

	data := randomBytes(11, 5<<20+999)
	putFile(t, s, alice, "film.mkv", data)
	stored := storedBytes(s)

	m = scrape(t, s)
	if got := m.sumOver(t, "gramdav_worker_uploaded_today_bytes", "w1", "w2"); got != stored {
		t.Errorf("the Workers uploaded %v bytes today, say the metrics; Telegram holds %v", got, stored)
	}
	if got := m.sumOver(t, "gramdav_worker_uploaded_bytes_total", "w1", "w2"); got != stored {
		t.Errorf("the Workers uploaded %v bytes in all, say the metrics; Telegram holds %v", got, stored)
	}

	_, body, err := get(t, s, alice, davPath("alice", "film.mkv"), nil)
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("GET film.mkv: %d bytes, err %v", len(body), err)
	}
	m = scrape(t, s)
	if got := m.sumOver(t, "gramdav_worker_downloaded_bytes_total", "w1", "w2"); got != stored {
		t.Errorf("the Workers downloaded %v bytes to read the file, say the metrics; it is %v bytes in Telegram", got, stored)
	}
}

// workerOf is the Worker of w1 and w2 behind phone.
func workerOf(s *gramdavtest.Server, phone string) string {
	if s.Phone("w1") == phone {
		return "w1"
	}
	return "w2"
}

func TestMetricsCountFloodWaitsOfEachKindOnceAndTellHowLongAWorkerStillWaits(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	m := scrape(t, s)
	for _, w := range []string{"w1", "w2"} {
		for _, kind := range []string{"FLOOD_WAIT", "FLOOD_PREMIUM_WAIT"} {
			expectMetric(t, m, 0, "gramdav_worker_flood_waits_total", "worker", w, "kind", kind)
		}
		expectMetric(t, m, 0, "gramdav_worker_flood_wait_seconds", "worker", w)
	}
	want := map[string]map[string]float64{"w1": {}, "w2": {}}

	// A short flood wait while uploading, waited out in place.
	upload := &floodOnce{n: 3, flood: &telegram.FloodWaitError{Duration: 300 * time.Millisecond}}
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error { return upload.intercept(c) })
	data := randomBytes(12, 3<<20+5)
	putFile(t, s, alice, "film.mkv", data)
	want[workerOf(s, upload.phone.Load().(string))]["FLOOD_WAIT"]++

	// A long one while reading: every block request in flight with that
	// Worker gets it, and the read goes on with the other Worker.
	read := &floodAccount{n: 1, d: time.Hour}
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error { return read.intercept(c) })
	if _, body, err := get(t, s, alice, davPath("alice", "film.mkv"), nil); err != nil || !bytes.Equal(body, data) {
		t.Fatalf("GET film.mkv: %d bytes, err %v", len(body), err)
	}
	waiting := workerOf(s, read.phone.Load().(string))
	want[waiting]["FLOOD_PREMIUM_WAIT"]++

	m = scrape(t, s)
	for w, kinds := range want {
		for _, kind := range []string{"FLOOD_WAIT", "FLOOD_PREMIUM_WAIT"} {
			expectMetric(t, m, kinds[kind], "gramdav_worker_flood_waits_total", "worker", w, "kind", kind)
		}
	}
	left, _ := m.value("gramdav_worker_flood_wait_seconds", "worker", waiting)
	if since := time.Since(read.at.Load().(time.Time)); left > time.Hour.Seconds() || left < (time.Hour-since-time.Second).Seconds() {
		t.Errorf("%s waits %v s more, say the metrics; it was told to wait an hour %v ago", waiting, left, since)
	}
	expectMetric(t, m, 0, "gramdav_worker_flood_wait_seconds", "worker", map[string]string{"w1": "w2", "w2": "w1"}[waiting])
}

// putAsync PUTs data to path as cred in the background and sends the
// response status, or 0 if the request failed, on the returned channel.
func putAsync(s *gramdavtest.Server, cred gramdavtest.Credential, path string, data []byte) <-chan int {
	done := make(chan int, 1)
	go func() {
		req, err := http.NewRequest("PUT", s.URL+path, bytes.NewReader(data))
		if err != nil {
			done <- 0
			return
		}
		req.SetBasicAuth(cred.Name, cred.Password)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- 0
			return
		}
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	return done
}

func TestMetricsReportUploadsInProgressTheSlicesEachWorkerUploadsAndWhatTheSpoolHolds(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	m := scrape(t, s)
	expectMetric(t, m, 0, "gramdav_uploads_in_progress", "kind", "chunked")
	expectMetric(t, m, 0, "gramdav_uploads_in_progress", "kind", "plain")
	expectMetric(t, m, 0, "gramdav_spool_bytes")
	var held atomic.Bool
	held.Store(true)
	release := make(chan struct{})
	letGo := sync.OnceFunc(func() { held.Store(false); close(release) })
	t.Cleanup(letGo)
	holdSendDocument(s, held.Load, release)

	// A chunked upload whose first slice Telegram has not posted yet: the
	// spool holds all of its chunk, a slice and a half.
	chunkData := randomBytes(13, testSliceBytes+testSliceBytes/2)
	expectStatus(t, s.Do(t, "MKCOL", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusCreated, "MKCOL")
	expectStatus(t, s.Do(t, "PUT", uploadPath("alice", "up", chunk(0, len(chunkData)-1)), &alice, nil, string(chunkData)),
		http.StatusCreated, "PUT chunk")
	// And a plain PUT waiting for Telegram too, its body in the spool.
	plainData := randomBytes(14, 1<<20)
	plain := putAsync(s, alice, davPath("alice", "small.bin"), plainData)
	// The spool holds what both received in whole 64 KiB segments,
	// encrypted (16 bytes longer each); the rest of the chunked upload's
	// last segment waits in memory.
	spooled := float64((len(chunkData)>>16 + len(plainData)>>16) * (1<<16 + 16))

	eventually(t, "/metrics reports both uploads in progress and what the spool holds", func() bool {
		m := scrape(t, s)
		chunked, _ := m.value("gramdav_uploads_in_progress", "kind", "chunked")
		plain, _ := m.value("gramdav_uploads_in_progress", "kind", "plain")
		spool, _ := m.value("gramdav_spool_bytes")
		return chunked == 1 && plain == 1 && spool == spooled
	})
	m = scrape(t, s)
	expectMetric(t, m, spooled, "gramdav_spool_bytes")
	for _, w := range []string{"w1", "w2"} {
		// One slice each: every Worker uploads one at a time.
		expectMetric(t, m, 1, "gramdav_worker_uploading_slices", "worker", w)
	}

	letGo()
	if status := <-plain; status != http.StatusCreated {
		t.Errorf("plain PUT: status %d, want 201", status)
	}
	expectStatus(t, s.Do(t, "DELETE", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusNoContent, "DELETE upload")
	eventually(t, "/metrics reports no upload in progress and an empty spool", func() bool {
		m := scrape(t, s)
		chunked, _ := m.value("gramdav_uploads_in_progress", "kind", "chunked")
		plain, _ := m.value("gramdav_uploads_in_progress", "kind", "plain")
		spool, _ := m.value("gramdav_spool_bytes")
		return chunked == 0 && plain == 0 && spool == 0 && m.sumOver(t, "gramdav_worker_uploading_slices", "w1", "w2") == 0
	})
}

func TestMetricsReportTheLatencyOfEveryBlockReadAndTheRequestsSentAgain(t *testing.T) {
	const resendAfter = 500 * time.Millisecond
	s, alice, _ := startWithStorage(t, withRead(func(r *config.Read) { r.ResendAfter = config.Duration(resendAfter) }))
	data := randomBytes(15, 4<<20+3)
	putFile(t, s, alice, "film.mkv", data)
	// One slice, so one block per started MiB of what Telegram stores.
	blocks := float64((int(storedBytes(s)) + 1<<20 - 1) >> 20)
	m := scrape(t, s)
	expectMetric(t, m, 0, "gramdav_read_block_seconds_count")
	expectMetric(t, m, 0, "gramdav_read_block_resends_total")

	// The first block request takes 5 seconds: it is sent again after
	// half a second, and the second request answers at once.
	var calls atomic.Int64
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method == fake.MethodGetFile && calls.Add(1) == 1 {
			return latency(5 * time.Second)(ctx)
		}
		return nil
	})
	if body, _ := timedGet(t, s, alice, davPath("alice", "film.mkv")); !bytes.Equal(body, data) {
		t.Fatalf("GET film.mkv: %d bytes that differ from those written", len(body))
	}

	m = scrape(t, s)
	expectMetric(t, m, blocks, "gramdav_read_block_seconds_count")
	expectMetric(t, m, blocks, "gramdav_read_block_seconds_bucket", "le", "+Inf")
	expectMetric(t, m, 1, "gramdav_read_block_resends_total")
	expectMetric(t, m, 0, "gramdav_read_block_switches_total")
	expectMetric(t, m, 0, "gramdav_read_block_failures_total")
	// The slow block took the resend threshold and a little more; the
	// others far less.
	expectMetric(t, m, blocks-1, "gramdav_read_block_seconds_bucket", "le", "0.5")
	expectMetric(t, m, blocks, "gramdav_read_block_seconds_bucket", "le", "1")
	if sum, _ := m.value("gramdav_read_block_seconds_sum"); sum < resendAfter.Seconds() || sum > 5 {
		t.Errorf("the blocks took %v s together, say the metrics; want a little over %v", sum, resendAfter)
	}
}

func TestMetricsReportTheReadStreamsEachWorkerServes(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	data := randomBytes(16, 2<<20)
	putFile(t, s, alice, "film.mkv", data)
	var held atomic.Bool
	held.Store(true)
	release := make(chan struct{})
	letGo := sync.OnceFunc(func() { held.Store(false); close(release) })
	t.Cleanup(letGo)
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method == fake.MethodGetFile && held.Load() {
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})

	done := make(chan []byte, 1)
	go func() {
		req, _ := http.NewRequest("GET", s.URL+davPath("alice", "film.mkv"), nil)
		req.SetBasicAuth(alice.Name, alice.Password)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- nil
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		done <- body
	}()
	eventually(t, "/metrics reports one read stream", func() bool {
		return scrape(t, s).sumOver(t, "gramdav_worker_read_streams", "w1", "w2") == 1
	})

	letGo()
	if body := <-done; !bytes.Equal(body, data) {
		t.Fatalf("GET film.mkv: %d bytes that differ from those written", len(body))
	}
	eventually(t, "/metrics reports no read stream", func() bool {
		return scrape(t, s).sumOver(t, "gramdav_worker_read_streams", "w1", "w2") == 0
	})
}

// expectTimestamp checks that a series holds a Unix time between from and
// to (to the second).
func expectTimestamp(t *testing.T, m scraped, from, to time.Time, name string, labels ...string) {
	t.Helper()
	v, ok := m.value(name, labels...)
	if !ok {
		t.Errorf("/metrics has no series %s", series(name, labels...))
		return
	}
	if at := time.Unix(0, int64(v*1e9)); at.Before(from.Truncate(time.Second)) || at.After(to) {
		t.Errorf("/metrics: %s = %v (%v), want a time between %v and %v", series(name, labels...), v, at, from, to)
	}
}

func TestMetricsReportDamagedFilesAndTheLastIntegrityCheck(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	m := scrape(t, s)
	expectMetric(t, m, 0, "gramdav_damaged_files")
	expectMetric(t, m, 0, "gramdav_integrity_last_check_timestamp_seconds")
	film := putFile(t, s, alice, "film.mkv", randomBytes(17, 2*testSliceBytes))
	putFile(t, s, alice, "other.bin", randomBytes(18, 1000))
	s.Telegram.DeleteMessage(film[1].channel, film[1].id)

	before := time.Now()
	if _, err := s.CLI(t, "check"); err != nil {
		t.Fatalf("gramdav check: %v", err)
	}

	m = scrape(t, s)
	expectMetric(t, m, 1, "gramdav_damaged_files")
	expectTimestamp(t, m, before, time.Now(), "gramdav_integrity_last_check_timestamp_seconds")
	expectMetric(t, m, 0, "gramdav_integrity_last_check_unchecked_messages")
}

func TestMetricsReportTheLastBackupAndWhetherBackupsFail(t *testing.T) {
	t.Run("backups succeed", func(t *testing.T) {
		backups := t.TempDir()
		before := time.Now()
		s := gramdavtest.Start(t, withBackups(t, backups), withBackupInterval(time.Hour))
		eventually(t, "/metrics reports a backup", func() bool {
			v, _ := scrape(t, s).value("gramdav_backup_last_success_timestamp_seconds")
			return v > 0
		})
		m := scrape(t, s)
		if files := backupFiles(t, backups); len(files) != 1 {
			t.Fatalf("backups %v, want one", files)
		}
		expectMetric(t, m, 1, "gramdav_backup_enabled")
		expectMetric(t, m, 0, "gramdav_backup_failing")
		expectTimestamp(t, m, before, time.Now(), "gramdav_backup_last_success_timestamp_seconds")
		expectMetric(t, m, 0, "gramdav_backup_last_failure_timestamp_seconds")
		expectTimestamp(t, m, before.Add(time.Hour), time.Now().Add(time.Hour), "gramdav_backup_next_timestamp_seconds")
	})
	t.Run("backups fail", func(t *testing.T) {
		before := time.Now()
		s := gramdavtest.Start(t, gramdavtest.WithConfig(func(c *config.Config) {
			c.Backup.Enabled, c.Backup.Dir = true, t.TempDir()
			c.Backup.PgDump = filepath.Join(t.TempDir(), "no-pg_dump")
		}))
		eventually(t, "/metrics reports the backup failing", func() bool {
			v, _ := scrape(t, s).value("gramdav_backup_failing")
			return v == 1
		})
		m := scrape(t, s)
		expectMetric(t, m, 1, "gramdav_backup_enabled")
		expectMetric(t, m, 0, "gramdav_backup_last_success_timestamp_seconds")
		expectTimestamp(t, m, before, time.Now(), "gramdav_backup_last_failure_timestamp_seconds")
	})
	t.Run("backups off", func(t *testing.T) {
		m := scrape(t, gramdavtest.Start(t))
		expectMetric(t, m, 0, "gramdav_backup_enabled")
		expectMetric(t, m, 0, "gramdav_backup_failing")
		expectMetric(t, m, 0, "gramdav_backup_last_success_timestamp_seconds")
	})
}

func TestMetricsReportTheMessagesAndBytesOfEachStorageChannelAndWhetherItTakesNewFiles(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize),
		gramdavtest.WithConfig(func(c *config.Config) { c.Channels.MaxMessages = 3 }))
	titles := map[int64]string{} // by Telegram ID
	for _, ch := range s.Telegram.Channels() {
		titles[ch.ID] = ch.Title
	}
	if len(titles) != 4 {
		t.Fatalf("%d storage channels, want 4", len(titles))
	}
	m := scrape(t, s)
	for _, title := range titles {
		expectMetric(t, m, 0, "gramdav_channel_messages", "channel", title)
		expectMetric(t, m, 0, "gramdav_channel_used_bytes", "channel", title)
		expectMetric(t, m, 1, "gramdav_channel_writable", "channel", title)
	}

	// A file of three slices, all in one channel (ADR-0005), which is
	// full then.
	size := 3*testSliceBytes - 5
	film := putFile(t, s, alice, "film.mkv", randomBytes(19, size))

	m = scrape(t, s)
	for id, title := range titles {
		want := map[bool][3]float64{true: {3, float64(size), 0}, false: {0, 0, 1}}[id == film[0].channel]
		expectMetric(t, m, want[0], "gramdav_channel_messages", "channel", title)
		expectMetric(t, m, want[1], "gramdav_channel_used_bytes", "channel", title)
		expectMetric(t, m, want[2], "gramdav_channel_writable", "channel", title)
	}
}

// documentedMetric matches a row of the metrics table in docs/metrics.md:
// | `name` | type | ...
var documentedMetric = regexp.MustCompile("(?m)^\\| `(gramdav_[a-z_]+)` \\| (counter|gauge|histogram) \\|")

func TestEveryMetricServedIsDocumentedWithItsTypeAndNothingElseIs(t *testing.T) {
	s, _, _ := startWithStorage(t)
	served := scrape(t, s).types
	doc, err := os.ReadFile(filepath.Join("..", "docs", "metrics.md"))
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]string{}
	for _, m := range documentedMetric.FindAllStringSubmatch(string(doc), -1) {
		documented[m[1]] = m[2]
	}
	for name, typ := range served {
		if documented[name] != typ {
			t.Errorf("/metrics serves %s (%s); docs/metrics.md lists it as %q", name, typ, documented[name])
		}
	}
	for name := range documented {
		if served[name] == "" {
			t.Errorf("docs/metrics.md lists %s, which /metrics does not serve", name)
		}
	}
}
