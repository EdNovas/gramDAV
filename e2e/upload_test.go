package e2e

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"gramdav/internal/config"
	"gramdav/internal/gramdavtest"
	"gramdav/internal/telegram/fake"
)

// Chunked uploads (Nextcloud protocol, ADR-0004): rclone uploads files
// larger than nextcloud_chunk_size (64 MiB in tests, as in the deployment
// docs) as MKCOL /dav/uploads/<user>/<dir>/, PUTs of chunks named by their
// byte ranges, and MOVE .../.file onto the destination.

// chunkedSize is the size of a file rclone uploads in chunks: one full
// 64 MiB chunk and a short last one, together a few dozen test slices.
const chunkedSize = 64<<20 + 3*testSliceBytes + 12345

// slicesOf is how many encrypted test slices a file of size bytes takes.
func slicesOf(size int) int { return (size + testSliceBytes - 1) / testSliceBytes }

// spoolBytes returns the bytes in the server's spool directory and how many
// files hold them.
func spoolBytes(s *gramdavtest.Server) (bytes int64, files int) {
	filepath.WalkDir(s.Config.Upload.SpoolDir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // files come and go while it walks
		}
		if info, err := d.Info(); err == nil {
			bytes += info.Size()
			files++
		}
		return nil
	})
	return bytes, files
}

// watchSpool samples the size of the spool until the returned function is
// called, which returns the largest size seen.
func watchSpool(t *testing.T, s *gramdavtest.Server) (peak func() int64) {
	t.Helper()
	var (
		max  int64
		stop = make(chan struct{})
		wg   sync.WaitGroup
	)
	wg.Go(func() {
		for {
			if n, _ := spoolBytes(s); n > max {
				max = n
			}
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Microsecond):
			}
		}
	})
	var once sync.Once
	peak = func() int64 {
		once.Do(func() { close(stop); wg.Wait() })
		return max
	}
	t.Cleanup(func() { peak() })
	return peak
}

// expectEmptySpool waits until the spool holds no file.
func expectEmptySpool(t *testing.T, s *gramdavtest.Server) {
	t.Helper()
	eventually(t, "the spool is empty", func() bool { _, files := spoolBytes(s); return files == 0 })
}

func TestRcloneUploadsALargeFileInChunksThroughASpoolOfAtMostTwoSlices(t *testing.T) {
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize))
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(1, chunkedSize)})
	peak := watchSpool(t, s)

	rc.MustRun(t, "copy", local, "alice:media")

	p := peak()
	rc.MustRun(t, "check", local, "alice:media")
	rc.MustRun(t, "check", "--download", local, "alice:media")
	if got, want := messageCount(s), slicesOf(chunkedSize); got != want {
		t.Errorf("storage channels hold %d messages, want one per slice: %d", got, want)
	}
	if p == 0 || p > 2*testSliceSize {
		t.Errorf("the spool held at most %d bytes during the upload, want some and at most two slices (%d bytes)", p, 2*testSliceSize)
	}
	expectEmptySpool(t, s)
}

// isChunkPut reports whether r sends a chunk of a chunked upload.
func isChunkPut(r *http.Request) bool {
	return r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/dav/uploads/")
}

// brokenChunk makes the first chunk PUT break off after half of its body
// has reached gramDAV, as when the connection fails, and the client get a
// 500. Later chunks go through. It counts chunk PUTs.
type brokenChunk struct {
	broke atomic.Bool
	puts  atomic.Int64
}

func (b *brokenChunk) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isChunkPut(r) {
			next.ServeHTTP(w, r)
			return
		}
		b.puts.Add(1)
		if b.broke.Swap(true) {
			next.ServeHTTP(w, r)
			return
		}
		body := r.Body
		r.Body = io.NopCloser(io.MultiReader(io.LimitReader(body, r.ContentLength/2), iotest.ErrReader(errors.New("connection reset"))))
		next.ServeHTTP(httptest.NewRecorder(), r)
		io.Copy(io.Discard, body)
		http.Error(w, "injected failure", http.StatusInternalServerError)
	})
}

func TestAChunkWhoseFirstAttemptBreaksOffIsSentAgainAndTheUploadSucceeds(t *testing.T) {
	var broken brokenChunk
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize), gramdavtest.WithMiddleware(broken.middleware))
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(5, chunkedSize)})

	rc.MustRun(t, "copy", local, "alice:media", "--low-level-retries", "3")

	rc.MustRun(t, "check", "--download", local, "alice:media")
	if got := broken.puts.Load(); got != 3 {
		t.Errorf("rclone sent %d chunk PUTs, want both chunks and the broken one again", got)
	}
	if got, want := messageCount(s), slicesOf(chunkedSize); got != want {
		t.Errorf("storage channels hold %d messages, want one per slice: %d", got, want)
	}
	expectEmptySpool(t, s)
}

// statusRecorder records the status a handler answers with.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

// countStatuses returns a middleware that calls count with the status of
// every request that match accepts.
func countStatuses(match func(*http.Request) bool, count func(status int)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !match(r) {
				next.ServeHTTP(w, r)
				return
			}
			rec := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(rec, r)
			count(rec.status)
		})
	}
}

func isUploadMove(r *http.Request) bool {
	return r.Method == "MOVE" && strings.HasPrefix(r.URL.Path, "/dav/uploads/")
}

func TestMoveAnswers423WhileTelegramIsSlowToConfirmTheLastSlicesAndThenSucceeds(t *testing.T) {
	var (
		moved   atomic.Bool
		locked  atomic.Int64
		release = make(chan struct{})
	)
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize), gramdavtest.WithClientWait(300*time.Millisecond),
		gramdavtest.WithMiddleware(countStatuses(func(r *http.Request) bool {
			if isUploadMove(r) {
				moved.Store(true)
			}
			return isUploadMove(r)
		}, func(status int) {
			if status == http.StatusLocked && locked.Add(1) == 2 {
				close(release)
			}
		})))
	// Telegram posts nothing sent after the first MOVE until two MOVEs were
	// answered 423.
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method == fake.MethodSendDocument && moved.Load() {
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(6, chunkedSize)})

	rc.MustRun(t, "copy", local, "alice:media", "--low-level-retries", "10")

	if got := locked.Load(); got < 2 {
		t.Errorf("%d MOVEs were answered 423, want at least 2", got)
	}
	rc.MustRun(t, "check", "--download", local, "alice:media")
	if got, want := messageCount(s), slicesOf(chunkedSize); got != want {
		t.Errorf("storage channels hold %d messages, want one per slice: %d", got, want)
	}
	expectEmptySpool(t, s)
}

// holdSendDocument makes Telegram post nothing while hold reports true.
func holdSendDocument(s *gramdavtest.Server, hold func() bool, release <-chan struct{}) {
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method == fake.MethodSendDocument && hold() {
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
}

func TestAChunkThatFindsTheSpoolFullGets503AfterWaitingAndRcloneSendsItAgain(t *testing.T) {
	var (
		full    atomic.Int64
		release = make(chan struct{})
	)
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize), gramdavtest.WithClientWait(300*time.Millisecond),
		gramdavtest.WithMiddleware(countStatuses(isChunkPut, func(status int) {
			if status == http.StatusServiceUnavailable && full.Add(1) == 2 {
				close(release)
			}
		})))
	// Telegram posts nothing until two chunk PUTs found the spool full.
	holdSendDocument(s, func() bool { return full.Load() < 2 }, release)
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(7, chunkedSize)})
	peak := watchSpool(t, s)

	rc.MustRun(t, "copy", local, "alice:media", "--low-level-retries", "10")

	if got := full.Load(); got < 2 {
		t.Errorf("%d chunk PUTs were answered 503, want at least 2", got)
	}
	if p := peak(); p > 2*testSliceSize {
		t.Errorf("the spool held up to %d bytes, more than two slices (%d bytes)", p, 2*testSliceSize)
	}
	rc.MustRun(t, "check", "--download", local, "alice:media")
	if got, want := messageCount(s), slicesOf(chunkedSize); got != want {
		t.Errorf("storage channels hold %d messages, want one per slice: %d", got, want)
	}
	expectEmptySpool(t, s)
}

// The spool's disk fills up in the middle of a chunk: the chunk gets 503
// once the disk has stayed full for the client wait. Sent again once there
// is room, the chunk adds to the spool what it does not hold yet, and the
// file reads back as sent, encrypted or not.
func TestAChunkCutShortByAFullDiskGets503AndSentAgainLeavesTheFileAsSent(t *testing.T) {
	for _, encrypt := range []bool{true, false} {
		t.Run(map[bool]string{true: "encrypted", false: "unencrypted"}[encrypt], func(t *testing.T) {
			s := gramdavtest.Start(t, gramdavtest.WithWorkers("w1"), withSliceSize(testSliceSize),
				gramdavtest.WithClientWait(300*time.Millisecond),
				gramdavtest.WithConfig(func(c *config.Config) { c.Encryption.Enabled = encrypt }))
			alice := s.AddCredential(t, "alice", false)
			data := randomBytes(21, 1<<20)
			put := func() gramdavtest.Response {
				t.Helper()
				return s.Do(t, "PUT", uploadPath("alice", "up", chunk(0, len(data)-1)), &alice, nil, string(data))
			}
			expectStatus(t, s.Do(t, "MKCOL", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusCreated, "MKCOL")

			// Room for one and a half 64 KiB segments: the disk fills up
			// in the middle of a write.
			s.SpoolDisk.Fill(100_000)
			expectStatus(t, put(), http.StatusServiceUnavailable, "PUT of the chunk while the disk is full")
			s.SpoolDisk.Free()
			expectStatus(t, put(), http.StatusCreated, "PUT of the chunk sent again")

			sum := map[string]string{"OC-Checksum": fmt.Sprintf("SHA1:%x", sha1.Sum(data))}
			var moved gramdavtest.Response
			eventually(t, "MOVE no longer answers 423", func() bool {
				moved = moveUpload(t, s, alice, "up", "a.bin", sum)
				return moved.Status != http.StatusLocked
			})
			expectStatus(t, moved, http.StatusCreated, "MOVE")
			got := s.Do(t, "GET", davPath("alice", "a.bin"), &alice, nil, "")
			if i := firstDifference(got.Body, string(data)); i >= 0 {
				t.Errorf("GET returns %d bytes that differ from the %d sent from byte %d on", len(got.Body), len(data), i)
			}
			expectEmptySpool(t, s)
		})
	}
}

// firstDifference returns the offset of the first byte where a and b
// differ, or -1 if they are equal.
func firstDifference(a, b string) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	if len(a) != len(b) {
		return min(len(a), len(b))
	}
	return -1
}

func TestDeletingAnUploadInProgressLeavesNoSpoolAndNoMessages(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	var (
		posts   atomic.Int64
		release = make(chan struct{})
	)
	// The second slice's message is being posted when the upload is
	// cancelled.
	holdSendDocument(s, func() bool { return posts.Add(1) == 2 }, release)
	data := randomBytes(8, 3*testSliceBytes)
	expectStatus(t, s.Do(t, "MKCOL", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusCreated, "MKCOL")
	expectStatus(t, s.Do(t, "PUT", uploadPath("alice", "up", chunk(0, len(data)-1)), &alice, nil, string(data)),
		http.StatusCreated, "PUT")
	eventually(t, "the second slice is being posted", func() bool { return posts.Load() >= 2 })

	expectStatus(t, s.Do(t, "DELETE", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusNoContent, "DELETE")

	close(release)
	eventually(t, "every message of the upload is deleted", func() bool { return messageCount(s) == 0 })
	expectEmptySpool(t, s)
	expectStatus(t, s.Do(t, "PUT", uploadPath("alice", "up", chunk(len(data), len(data))), &alice, nil, "x"),
		http.StatusConflict, "PUT into the cancelled upload")
	expectStatus(t, moveUpload(t, s, alice, "up", "a.bin", nil), http.StatusConflict, "MOVE of the cancelled upload")
	expectStatus(t, s.Do(t, "DELETE", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusNotFound, "DELETE again")
	if exists(t, s, alice, "a.bin") {
		t.Error("the cancelled upload created its file")
	}
}

func TestARestartDuringAnOverwriteKeepsTheOldFileCleansUpAndRcloneUploadsItAgain(t *testing.T) {
	s, alice, rc := startWithStorage(t, withSliceSize(testSliceSize), gramdavtest.WithClientWait(300*time.Millisecond))
	old := randomBytes(9, 100<<10)
	rc.MustRun(t, "copy", writeLocal(t, map[string][]byte{"big.bin": old}), "alice:media")
	var (
		posts atomic.Int64
		hold  atomic.Bool
	)
	hold.Store(true)
	// Telegram posts three slices of the new content, then nothing until
	// gramDAV stops.
	holdSendDocument(s, func() bool { return posts.Add(1) > 3 && hold.Load() }, nil)
	local := writeLocal(t, map[string][]byte{"big.bin": randomBytes(10, chunkedSize)})
	done := make(chan error, 1)
	go func() {
		_, err := rc.Run("copy", local, "alice:media", "--low-level-retries", "100")
		done <- err
	}()
	eventually(t, "the upload is held up", func() bool { return posts.Load() > 3 })

	hold.Store(false)
	s.Restart(t)

	if err := <-done; err == nil {
		t.Fatal("rclone's upload survived the restart")
	}
	if got := s.Do(t, "GET", davPath("alice", "media/big.bin"), &alice, nil, ""); got.Body != string(old) {
		t.Errorf("after the restart, GET returns %d bytes, want the old file's %d", len(got.Body), len(old))
	}
	eventually(t, "the interrupted upload's messages are deleted", func() bool { return messageCount(s) == 1 })
	expectEmptySpool(t, s)

	rc.MustRun(t, "copy", local, "alice:media")

	rc.MustRun(t, "check", "--download", local, "alice:media")
	if got, want := messageCount(s), 1+slicesOf(chunkedSize); got != want {
		t.Errorf("storage channels hold %d messages, want the old file's and one per slice of the new one: %d", got, want)
	}
	expectEmptySpool(t, s)
}

func TestAnUploadNoRequestTouchesForTheIdleTimeoutIsCancelled(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize), gramdavtest.WithConfig(func(c *config.Config) {
		c.Upload.IdleTimeout = config.Duration(500 * time.Millisecond)
	}))
	data := randomBytes(11, 2*testSliceBytes+1)
	expectStatus(t, s.Do(t, "MKCOL", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusCreated, "MKCOL")
	expectStatus(t, s.Do(t, "PUT", uploadPath("alice", "up", chunk(0, len(data)-1)), &alice, nil, string(data)),
		http.StatusCreated, "PUT")
	eventually(t, "two slices are posted", func() bool { return messageCount(s) == 2 })

	eventually(t, "the idle upload's messages are deleted", func() bool { return messageCount(s) == 0 })

	expectEmptySpool(t, s)
	expectStatus(t, moveUpload(t, s, alice, "up", "a.bin", nil), http.StatusConflict, "MOVE of the idle upload")
}

func TestTheSlicesOfARefusedPutThatGramdavStoppedBeforeDeletingAreDeletedAfterARestart(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	var (
		hold    atomic.Bool
		deletes atomic.Int64
	)
	hold.Store(true)
	// Telegram deletes nothing until gramDAV stops.
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method == fake.MethodDeleteMessages && hold.Load() {
			deletes.Add(1)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	wrong := fmt.Sprintf("SHA1:%x", sha1.Sum([]byte("something else")))
	// The body's first slice is posted before the rest arrives.
	data := randomBytes(12, testSliceBytes+1000)
	body, w := io.Pipe()
	go func() {
		w.Write(data[:testSliceBytes])
		for deadline := time.Now().Add(10 * time.Second); messageCount(s) == 0 && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
		w.Write(data[testSliceBytes:])
		w.Close()
	}()
	req, err := http.NewRequest("PUT", s.URL+davPath("alice", "a.bin"), body)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(alice.Name, alice.Password)
	req.Header.Set("OC-Checksum", wrong)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT with a wrong OC-Checksum: status %d, want 400", resp.StatusCode)
	}
	eventually(t, "gramDAV deletes the refused slice", func() bool { return deletes.Load() > 0 })

	hold.Store(false)
	s.Restart(t)

	eventually(t, "the refused slice is deleted", func() bool { return messageCount(s) == 0 })
}

func TestASliceBeingPostedWhenGramdavStopsIsRecordedAndDeletedAfterTheRestart(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	posting, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	// Telegram takes the first slice's message, and answers only once
	// gramDAV is stopping, or never.
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		if c.Method == fake.MethodSendDocument && held.CompareAndSwap(false, true) {
			close(posting)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return nil
	})
	data := randomBytes(13, testSliceBytes+1000)
	expectStatus(t, s.Do(t, "MKCOL", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusCreated, "MKCOL")
	expectStatus(t, s.Do(t, "PUT", uploadPath("alice", "up", chunk(0, len(data)-1)), &alice, nil, string(data)),
		http.StatusCreated, "PUT")
	<-posting

	stopped := make(chan struct{})
	go func() {
		s.Stop(t)
		close(stopped)
	}()
	time.Sleep(200 * time.Millisecond)
	close(release)
	<-stopped
	if n := messageCount(s); n != 1 {
		t.Fatalf("storage channels hold %d messages, want the one Telegram took", n)
	}
	s.Restart(t)

	eventually(t, "the stopped upload's message is deleted", func() bool { return messageCount(s) == 0 })
	expectEmptySpool(t, s)
}

// uploadPath is the path of name in the upload directory dir of user.
func uploadPath(user, dir, name string) string {
	return "/dav/uploads/" + user + "/" + dir + "/" + name
}

// chunk is the name rclone gives the chunk holding the bytes [first, last].
func chunk(first, last int) string { return fmt.Sprintf("%015d-%015d", first, last) }

// moveUpload sends the MOVE that commits the upload dir to the file p.
func moveUpload(t *testing.T, s *gramdavtest.Server, cred gramdavtest.Credential, dir, p string, header map[string]string) gramdavtest.Response {
	t.Helper()
	h := map[string]string{"Destination": s.URL + davPath(cred.Name, p)}
	for k, v := range header {
		h[k] = v
	}
	return s.Do(t, "MOVE", uploadPath(cred.Name, dir, ".file"), &cred, h, "")
}

func TestARepeatedChunkKeepsTheBytesReceivedFirstAndAChunkAfterAGapGets400(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	data := randomBytes(2, 3<<20)
	put := func(first, last int, body []byte) gramdavtest.Response {
		t.Helper()
		return s.Do(t, "PUT", uploadPath("alice", "up", chunk(first, last)), &alice, nil, string(body))
	}
	expectStatus(t, s.Do(t, "MKCOL", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusCreated, "MKCOL")
	expectStatus(t, put(0, 1<<20-1, data[:1<<20]), http.StatusCreated, "PUT of the first chunk")

	expectStatus(t, put(1<<20+1, 2<<20-1, data[1<<20+1:2<<20]), http.StatusBadRequest, "PUT of a chunk after a gap")

	// A chunk sent again, starting inside the bytes received, with other
	// bytes there: what the spool holds stands (ADR-0006).
	again := append(randomBytes(99, 1<<19), data[1<<20:2<<20]...)
	expectStatus(t, put(1<<20-1<<19, 2<<20-1, again), http.StatusCreated, "PUT of an overlapping chunk")
	expectStatus(t, put(2<<20, 3<<20-1, data[2<<20:]), http.StatusCreated, "PUT of the last chunk")
	expectStatus(t, put(0, 1<<20-1, randomBytes(98, 1<<20)), http.StatusCreated, "PUT of the first chunk again")
	expectStatus(t, moveUpload(t, s, alice, "up", "a.bin", nil), http.StatusCreated, "MOVE")

	if got := s.Do(t, "GET", davPath("alice", "a.bin"), &alice, nil, ""); got.Body != string(data) {
		t.Errorf("GET returns %d bytes that differ from the %d first received", len(got.Body), len(data))
	}
}

func TestMoveOfAnUnknownUploadGets409AndARepeatedMoveSucceedsForAnHour(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	data := randomBytes(3, 100<<10)

	expectStatus(t, moveUpload(t, s, alice, "never-started", "a.bin", nil), http.StatusConflict, "MOVE of an unknown upload")

	expectStatus(t, s.Do(t, "MKCOL", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusCreated, "MKCOL")
	expectStatus(t, s.Do(t, "PUT", uploadPath("alice", "up", chunk(0, len(data)-1)), &alice, nil, string(data)),
		http.StatusCreated, "PUT")
	expectStatus(t, moveUpload(t, s, alice, "up", "a.bin", nil), http.StatusCreated, "MOVE")

	if got := moveUpload(t, s, alice, "up", "a.bin", nil); got.Status/100 != 2 {
		t.Errorf("repeated MOVE: status %d, want success", got.Status)
	}
	expectStatus(t, moveUpload(t, s, alice, "up", "elsewhere.bin", nil), http.StatusConflict, "MOVE of the committed upload elsewhere")
	s.Clock.Advance(time.Hour + time.Minute)
	expectStatus(t, moveUpload(t, s, alice, "up", "a.bin", nil), http.StatusConflict, "MOVE repeated after an hour")
	if got := s.Do(t, "GET", davPath("alice", "a.bin"), &alice, nil, ""); got.Body != string(data) {
		t.Errorf("GET returns %d bytes that differ from the %d uploaded", len(got.Body), len(data))
	}
}

func TestMoveWithAWrongChecksumIsRefusedKeepsTheOldFileAndLeavesNothing(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "a.bin"), &alice, nil, "old content"), http.StatusCreated, "PUT old content")
	data := randomBytes(4, 3*testSliceBytes+5)
	expectStatus(t, s.Do(t, "MKCOL", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusCreated, "MKCOL")
	expectStatus(t, s.Do(t, "PUT", uploadPath("alice", "up", chunk(0, len(data)-1)), &alice, nil, string(data)),
		http.StatusCreated, "PUT")
	wrong := fmt.Sprintf("SHA1:%x", sha1.Sum([]byte("something else")))

	resp := moveUpload(t, s, alice, "up", "a.bin", map[string]string{"OC-Checksum": wrong})

	expectStatus(t, resp, http.StatusBadRequest, "MOVE with a wrong OC-Checksum")
	if got := s.Do(t, "GET", davPath("alice", "a.bin"), &alice, nil, ""); got.Body != "old content" {
		t.Errorf("after the refused MOVE, GET returns %d bytes, want the old content", len(got.Body))
	}
	eventually(t, "only the old file's slice is left", func() bool { return messageCount(s) == 1 })
	expectEmptySpool(t, s)
	right := fmt.Sprintf("SHA1:%x", sha1.Sum(data))
	expectStatus(t, moveUpload(t, s, alice, "up", "a.bin", map[string]string{"OC-Checksum": right}),
		http.StatusConflict, "MOVE of the refused upload with the right checksum")
}
