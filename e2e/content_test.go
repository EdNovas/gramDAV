package e2e

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gramdav/internal/config"
	"gramdav/internal/gramdavtest"
	"gramdav/internal/telegram/fake"
	"gramdav/internal/testenv"
)

// startWithStorage starts a server with two Workers (and so four storage
// channels) and returns it with an rclone that has the remote alice:.
func startWithStorage(t *testing.T, opts ...gramdavtest.Option) (*gramdavtest.Server, gramdavtest.Credential, *testenv.Rclone) {
	t.Helper()
	s := gramdavtest.Start(t, append([]gramdavtest.Option{gramdavtest.WithWorkers("w1", "w2")}, opts...)...)
	alice := s.AddCredential(t, "alice", false)
	return s, alice, s.Rclone(t, alice)
}

// randomBytes returns n reproducible pseudo-random bytes.
func randomBytes(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// writeLocal writes files (name -> content) into a new temporary directory
// and returns it.
func writeLocal(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRcloneWritesAFileAndReadsItBack(t *testing.T) {
	_, _, rc := startWithStorage(t)
	local := writeLocal(t, map[string][]byte{"film.mkv": randomBytes(1, 100<<10)})

	rc.MustRun(t, "copy", local, "alice:media")

	rc.MustRun(t, "check", "--download", local, "alice:media")
}

// testSliceSize is a slice size that makes files of a few MiB span several
// slices; unencrypted, slice boundaries are off every 4 KiB and 1 MiB
// boundary.
const testSliceSize = 2_700_001

// testSliceBytes is how many bytes of a file an encrypted slice of
// testSliceSize holds: the 41 whole 64 KiB segments that fit, each stored
// 16 bytes longer (41 × 65552 = 2,687,632 stored bytes).
const testSliceBytes = 41 << 16

func withSliceSize(n int64) gramdavtest.Option {
	return gramdavtest.WithConfig(func(c *config.Config) { c.Worker.SliceSize = config.Size(n) })
}

// sha1sums parses `rclone sha1sum` output into name -> hex.
func sha1sums(t *testing.T, out string) map[string]string {
	t.Helper()
	sums := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		sum, name, ok := strings.Cut(line, "  ")
		if !ok {
			t.Fatalf("unexpected sha1sum line %q", line)
		}
		sums[name] = sum
	}
	return sums
}

// messageCount is the number of messages in all storage channels.
func messageCount(s *gramdavtest.Server) int {
	n := 0
	for _, ch := range s.Telegram.Channels() {
		n += len(s.Telegram.Messages(ch.ID))
	}
	return n
}

func TestRcloneWritesFilesOfManySizesInSlicesAndChecksThemWithSHA1(t *testing.T) {
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize))
	files := map[string][]byte{}
	wantSlices := 0
	for i, size := range []int{0, 1, 4095, 4096, 1<<16 - 1, 1 << 16, 1<<16 + 1, 1<<20 - 1, 1 << 20, 1<<20 + 1,
		testSliceBytes - 1, testSliceBytes, testSliceBytes + 1, 2*testSliceBytes + 12345, 10<<20 + 7, 64 << 20} {
		files[fmt.Sprintf("f%02d-%d.bin", i, size)] = randomBytes(uint64(i), size)
		wantSlices += (size + testSliceBytes - 1) / testSliceBytes
	}
	local := writeLocal(t, files)

	rc.MustRun(t, "copy", local, "alice:sizes")

	rc.MustRun(t, "check", local, "alice:sizes")
	rc.MustRun(t, "check", "--download", local, "alice:sizes")
	sums := sha1sums(t, rc.MustRun(t, "sha1sum", "alice:sizes"))
	for name, data := range files {
		if want := fmt.Sprintf("%x", sha1.Sum(data)); sums[name] != want {
			t.Errorf("%s: server reports SHA-1 %q, want %s", name, sums[name], want)
		}
	}
	if n := messageCount(s); n != wantSlices {
		t.Errorf("storage channels hold %d messages, want one per slice: %d", n, wantSlices)
	}
}

func TestRcloneKeepsModTimesOfFilesWithContentAndTouchesThem(t *testing.T) {
	_, _, rc := startWithStorage(t)
	local := writeLocal(t, map[string][]byte{"a.bin": randomBytes(5, 70<<10)})
	written := time.Date(2023, 4, 5, 6, 7, 8, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(local, "a.bin"), written, written); err != nil {
		t.Fatal(err)
	}

	rc.MustRun(t, "copy", local, "alice:dir")

	if e := lsjson(t, rc, "alice:dir"); len(e) != 1 || !e[0].ModTime.Equal(written) || e[0].Size != 70<<10 {
		t.Errorf("after copy: listing %+v, want a.bin of 70 KiB modified %v", e, written)
	}

	touched := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)
	rc.MustRun(t, "touch", "-t", "2025-06-07T08:09:10", "alice:dir/a.bin")

	if e := lsjson(t, rc, "alice:dir"); len(e) != 1 || !e[0].ModTime.Equal(touched) {
		t.Errorf("after touch: listing %+v, want a.bin modified %v", e, touched)
	}
	rc.MustRun(t, "check", "--download", local, "alice:dir")
}

func TestRawRangeRequests(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	data := randomBytes(6, 3<<20+5)
	path := davPath("alice", "a.bin")
	expectStatus(t, s.Do(t, "PUT", path, &alice, map[string]string{"X-OC-Mtime": "1700000000"}, string(data)), http.StatusCreated, "PUT")
	lastModified := "Tue, 14 Nov 2023 22:13:20 GMT"
	size := len(data)

	for _, tc := range []struct {
		name         string
		header       map[string]string
		status       int
		body         []byte
		contentRange string
	}{
		{"no range", nil, http.StatusOK, data, ""},
		{"a range", map[string]string{"Range": "bytes=10-19"}, http.StatusPartialContent, data[10:20], fmt.Sprintf("bytes 10-19/%d", size)},
		{"an open range", map[string]string{"Range": "bytes=3145720-"}, http.StatusPartialContent, data[3145720:], fmt.Sprintf("bytes 3145720-%d/%d", size-1, size)},
		{"the last bytes", map[string]string{"Range": "bytes=-7"}, http.StatusPartialContent, data[size-7:], fmt.Sprintf("bytes %d-%d/%d", size-7, size-1, size)},
		{"a range past the end", map[string]string{"Range": fmt.Sprintf("bytes=%d-", size)}, http.StatusRequestedRangeNotSatisfiable, nil, fmt.Sprintf("bytes */%d", size)},
		{"several ranges", map[string]string{"Range": "bytes=0-1,5-6"}, http.StatusOK, data, ""},
		{"a matching If-Range", map[string]string{"Range": "bytes=0-1", "If-Range": lastModified}, http.StatusPartialContent, data[:2], fmt.Sprintf("bytes 0-1/%d", size)},
		{"a stale If-Range", map[string]string{"Range": "bytes=0-1", "If-Range": "Mon, 01 Jan 2001 00:00:00 GMT"}, http.StatusOK, data, ""},
	} {
		resp := s.Do(t, "GET", path, &alice, tc.header, "")
		expectStatus(t, resp, tc.status, "GET with "+tc.name)
		if tc.body != nil && resp.Body != string(tc.body) {
			t.Errorf("GET with %s: got %d bytes that differ from the %d expected", tc.name, len(resp.Body), len(tc.body))
		}
		if got := resp.Header.Get("Content-Range"); got != tc.contentRange {
			t.Errorf("GET with %s: Content-Range %q, want %q", tc.name, got, tc.contentRange)
		}
	}

	head := s.Do(t, "HEAD", path, &alice, nil, "")
	expectStatus(t, head, http.StatusOK, "HEAD")
	if head.Header.Get("Content-Length") != fmt.Sprint(size) || head.Header.Get("Last-Modified") != lastModified {
		t.Errorf("HEAD: Content-Length %q, Last-Modified %q; want %d and %s",
			head.Header.Get("Content-Length"), head.Header.Get("Last-Modified"), size, lastModified)
	}
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "empty"), &alice, nil, ""), http.StatusCreated, "PUT empty")
	if got := s.Do(t, "GET", davPath("alice", "empty"), &alice, map[string]string{"Range": "bytes=0-"}, ""); got.Status != http.StatusOK || got.Body != "" {
		t.Errorf("GET of an empty file with a range: status %d, %d bytes; want 200 and nothing", got.Status, len(got.Body))
	}
}

func TestPutWithContentWhereNoFileCanBeIsRefusedBeforeUploading(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	expectStatus(t, s.Do(t, "MKCOL", davPath("alice", "dir"), &alice, nil, ""), http.StatusCreated, "MKCOL dir")

	expectStatus(t, s.Do(t, "PUT", davPath("alice", "missing/a.bin"), &alice, nil, "content"),
		http.StatusConflict, "PUT into a missing directory")
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "dir"), &alice, nil, "content"),
		http.StatusMethodNotAllowed, "PUT onto a directory")

	if n := messageCount(s); n != 0 {
		t.Errorf("refused PUTs left %d messages in the channels", n)
	}
}

func TestGetOfAFileWhoseSliceIsGoneFails(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	expectStatus(t, s.Do(t, "PUT", davPath("alice", "a.bin"), &alice, nil, "some content"), http.StatusCreated, "PUT")
	for _, ch := range s.Telegram.Channels() {
		for _, m := range s.Telegram.Messages(ch.ID) {
			s.Telegram.DeleteMessage(ch.ID, m.ID)
		}
	}

	resp := s.Do(t, "GET", davPath("alice", "a.bin"), &alice, nil, "")

	// The file is damaged now (ticket 09).
	expectStatus(t, resp, http.StatusGone, "GET of a file whose slice is gone")
}

func TestOverwrittenAndDeletedContentKeepsItsSlicesInTheChannel(t *testing.T) {
	s, _, rc := startWithStorage(t)
	first := writeLocal(t, map[string][]byte{"a.bin": randomBytes(1, 300<<10)})
	second := writeLocal(t, map[string][]byte{"a.bin": randomBytes(2, 200<<10)})
	rc.MustRun(t, "copy", first, "alice:dir")

	rc.MustRun(t, "copy", second, "alice:dir")

	rc.MustRun(t, "check", "--download", second, "alice:dir")
	// Old content is only marked deleted: its slices stay in the channel
	// for the retention period (ticket 08).
	if n := messageCount(s); n != 2 {
		t.Errorf("after an overwrite the channels hold %d messages, want the old and the new one", n)
	}
	var about struct{ Used int64 }
	if err := json.Unmarshal([]byte(rc.MustRun(t, "about", "--json", "alice:")), &about); err != nil {
		t.Fatal(err)
	}
	if about.Used != 200<<10 {
		t.Errorf("quota used = %d, want only the current file's 200 KiB", about.Used)
	}

	rc.MustRun(t, "deletefile", "alice:dir/a.bin")

	assertPaths(t, lsjson(t, rc, "alice:dir"))
	if n := messageCount(s); n != 2 {
		t.Errorf("after a delete the channels hold %d messages, want both still", n)
	}
}

func TestPutAnswers503WhenTelegramConfirmsTooLateAndLeavesNoOrphan(t *testing.T) {
	s, alice, _ := startWithStorage(t, gramdavtest.WithClientWait(200*time.Millisecond))
	path := davPath("alice", "a.bin")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, "old content"), http.StatusCreated, "PUT old content")
	release := make(chan struct{})
	var deletes atomic.Int64
	s.Telegram.Intercept(func(ctx context.Context, c fake.Call) error {
		switch c.Method {
		case fake.MethodSendDocument:
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		case fake.MethodDeleteMessages:
			deletes.Add(1)
		}
		return nil
	})

	resp := s.Do(t, "PUT", path, &alice, nil, string(randomBytes(9, 100<<10)))

	expectStatus(t, resp, http.StatusServiceUnavailable, "PUT that Telegram does not confirm in time")
	if got := s.Do(t, "GET", path, &alice, nil, ""); got.Body != "old content" {
		t.Errorf("after the refused PUT, GET returns %d bytes, want the old content", len(got.Body))
	}
	close(release)
	eventually(t, "the late slice is deleted again", func() bool { return deletes.Load() > 0 && messageCount(s) == 1 })
}

func TestNewFilesGoToTheLeastUsedChannelThatIsNotFull(t *testing.T) {
	s := gramdavtest.Start(t, gramdavtest.WithWorkers("w1"),
		gramdavtest.WithConfig(func(c *config.Config) { c.Channels.MaxMessages = 2 }))
	alice := s.AddCredential(t, "alice", false)
	put := func(name string, size int) gramdavtest.Response {
		t.Helper()
		return s.Do(t, "PUT", davPath("alice", name), &alice, nil, string(randomBytes(uint64(size), size)))
	}
	// messages returns how many messages each of w1's two channels holds,
	// the fuller one first.
	messages := func() [2]int {
		t.Helper()
		var n []int
		for _, ch := range s.Telegram.Channels() {
			n = append(n, len(s.Telegram.Messages(ch.ID)))
		}
		if len(n) != 2 {
			t.Fatalf("Telegram has %d channels, want 2", len(n))
		}
		return [2]int{max(n[0], n[1]), min(n[0], n[1])}
	}
	expectStatus(t, put("big", 100<<10), http.StatusCreated, "PUT big")
	expectStatus(t, put("small1", 10), http.StatusCreated, "PUT small1")
	expectStatus(t, put("small2", 10), http.StatusCreated, "PUT small2")
	// small1 and small2 went to the channel without the big file, which is
	// now full although it still holds fewer bytes.
	if got := messages(); got != [2]int{2, 1} {
		t.Fatalf("messages per channel = %v, want [2 1]", got)
	}

	expectStatus(t, put("small3", 10), http.StatusCreated, "PUT small3")

	if got := messages(); got != [2]int{2, 2} {
		t.Errorf("messages per channel = %v, want [2 2]: small3 should have gone to the channel holding the big file", got)
	}
	for _, r := range listRows(t, s, "channel") {
		expectRow(t, r, map[string]string{"WRITABLE": "no", "MESSAGES": "2"})
	}
	expectStatus(t, put("small4", 10), http.StatusInsufficientStorage, "PUT when every channel is full")
	if exists(t, s, alice, "small4") {
		t.Error("the refused PUT created small4")
	}
}

// putStream PUTs body to path without telling its length, as a chunked
// request body.
func putStream(t *testing.T, s *gramdavtest.Server, cred gramdavtest.Credential, path string, body []byte) int {
	t.Helper()
	req, err := http.NewRequest("PUT", s.URL+path, io.MultiReader(bytes.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(cred.Name, cred.Password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", path, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestPutLargerThanMaxPutSizeGets413AndLeavesNothing(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(300<<10), gramdavtest.WithConfig(func(c *config.Config) {
		c.WebDAV.MaxPutSize = 1 << 20
	}))
	exact := randomBytes(1, 1<<20)

	expectStatus(t, s.Do(t, "PUT", davPath("alice", "declared"), &alice, nil, string(randomBytes(2, 1<<20+1))),
		http.StatusRequestEntityTooLarge, "PUT of max_put_size + 1 bytes")
	if got := putStream(t, s, alice, davPath("alice", "streamed"), randomBytes(3, 1<<20+1)); got != http.StatusRequestEntityTooLarge {
		t.Errorf("PUT of max_put_size + 1 bytes of unknown length: status %d, want 413", got)
	}
	if got := putStream(t, s, alice, davPath("alice", "exact"), exact); got != http.StatusCreated {
		t.Errorf("PUT of max_put_size bytes of unknown length: status %d, want 201", got)
	}

	if exists(t, s, alice, "declared") || exists(t, s, alice, "streamed") {
		t.Error("a refused PUT created its file")
	}
	if got := s.Do(t, "GET", davPath("alice", "exact"), &alice, nil, ""); got.Body != string(exact) {
		t.Errorf("GET exact returned %d bytes that differ from the %d written", len(got.Body), len(exact))
	}
	// The streamed upload had sent slices before it turned out too large.
	eventually(t, "only the slices of exact are left", func() bool { return messageCount(s) == 4 })
}

func TestPutWithWrongChecksumGets400AndKeepsTheOldFile(t *testing.T) {
	s, alice, _ := startWithStorage(t)
	path := davPath("alice", "a.bin")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, "old content"), http.StatusCreated, "PUT old content")
	data := randomBytes(4, 50<<10)
	right := fmt.Sprintf("SHA1:%x", sha1.Sum(data))
	wrong := fmt.Sprintf("SHA1:%x", sha1.Sum([]byte("something else")))

	resp := s.Do(t, "PUT", path, &alice, map[string]string{"OC-Checksum": wrong}, string(data))

	expectStatus(t, resp, http.StatusBadRequest, "PUT with a wrong OC-Checksum")
	if got := s.Do(t, "GET", path, &alice, nil, ""); got.Body != "old content" {
		t.Errorf("after the refused PUT, GET returns %d bytes, want the old content", len(got.Body))
	}
	eventually(t, "the refused content's slice is deleted", func() bool { return messageCount(s) == 1 })
	expectStatus(t, s.Do(t, "PUT", path, &alice, map[string]string{"OC-Checksum": right}, string(data)),
		http.StatusNoContent, "PUT with the right OC-Checksum")
}

func TestReadSurvivesFileReferencesExpiringMidway(t *testing.T) {
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize))
	data := randomBytes(3, 3*testSliceSize)
	local := writeLocal(t, map[string][]byte{"film.mkv": data})
	rc.MustRun(t, "copy", local, "alice:media")
	// The third, sixth and ninth block requests find every file reference
	// handed out so far expired, as Telegram's do after some hours. (A
	// read fetches blocks in parallel, so every request in flight then
	// needs a new reference; a read gives up after the third expiry in a
	// row of one request.)
	var getFiles atomic.Int64
	s.Telegram.Intercept(func(_ context.Context, c fake.Call) error {
		if c.Method != fake.MethodGetFile {
			return nil
		}
		if n := getFiles.Add(1); n%3 == 0 && n <= 9 {
			s.Telegram.ExpireFileReferences()
		}
		return nil
	})

	rc.MustRun(t, "check", "--download", local, "alice:media")

	if getFiles.Load() < 3 {
		t.Fatalf("only %d block requests; no reference expired during the read", getFiles.Load())
	}
}

func TestRcloneCatReadsRangesAcrossBlockSegmentAndSliceBoundaries(t *testing.T) {
	for _, format := range []struct {
		name    string
		encrypt bool
		// sliceBytes is how many bytes of the file a slice holds.
		sliceBytes int
	}{
		{"encrypted", true, testSliceBytes},
		{"unencrypted", false, testSliceSize},
	} {
		t.Run(format.name, func(t *testing.T) {
			_, _, rc := startWithStorage(t, withSliceSize(testSliceSize),
				gramdavtest.WithConfig(func(c *config.Config) { c.Encryption.Enabled = format.encrypt }))
			slice := format.sliceBytes
			// Three full slices and one of two 64 KiB segments and a
			// short one.
			size := 3*slice + 2<<16 + 999
			data := randomBytes(7, size)
			rc.MustRun(t, "copy", writeLocal(t, map[string][]byte{"big.bin": data}), "alice:r")

			for _, r := range []struct {
				name          string
				offset, count int
			}{
				{"first byte", 0, 1},
				{"inside a segment", 1000, 3000},
				{"across a segment boundary", 1<<16 - 5, 10},
				{"a whole segment", 1 << 16, 1 << 16},
				// Segment 15 is stored at bytes 983,280-1,048,831 of
				// its slice, across the first 1 MiB block boundary.
				{"inside a segment stored across a 1 MiB boundary", 15<<16 + 60000, 5000},
				{"first block", 0, 1 << 20},
				{"across a 4 KiB boundary", 4095, 2},
				{"across the first 1 MiB boundary", 1<<20 - 10, 20},
				{"across a 1 MiB boundary inside the second slice", slice + 1<<20 - 3, 6},
				{"across a slice boundary", slice - 7, 14},
				{"several blocks over two slices", slice - 1<<20 - 5, 3 << 20},
				{"all slices", 5, size - 10},
				{"into the short last segment", size - 999 - 10, 20},
				{"inside the short last segment", size - 100, 50},
				{"the end", size - 100, 100},
				{"past the end", size - 10, 1000},
				{"from an offset to the end", 2*slice - 1, -1},
			} {
				end := size
				if r.count >= 0 {
					end = min(r.offset+r.count, size)
				}
				out := rc.MustRun(t, "cat", "--offset", fmt.Sprint(r.offset), "--count", fmt.Sprint(r.count), "alice:r/big.bin")
				if !bytes.Equal([]byte(out), data[r.offset:end]) {
					t.Errorf("%s (offset %d, count %d): got %d bytes that differ from the %d written there", r.name, r.offset, r.count, len(out), end-r.offset)
				}
			}
		})
	}
}
