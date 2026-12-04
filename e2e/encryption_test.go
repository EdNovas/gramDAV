package e2e

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"gramdav/internal/config"
	"gramdav/internal/gramdavtest"
)

// storedMessages returns the content of every message in all storage
// channels.
func storedMessages(s *gramdavtest.Server) [][]byte {
	var out [][]byte
	for _, ch := range s.Telegram.Channels() {
		for _, m := range s.Telegram.Messages(ch.ID) {
			out = append(out, m.Data)
		}
	}
	return out
}

// get GETs path and reads the body as far as the server sends it. err is
// the error that ended reading the body, if any.
func get(t *testing.T, s *gramdavtest.Server, cred gramdavtest.Credential, path string, header map[string]string) (status int, body []byte, err error) {
	t.Helper()
	req, err := http.NewRequest("GET", s.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(cred.Name, cred.Password)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

func TestReadingASegmentChangedInTelegramFailsWhileOtherSegmentsRead(t *testing.T) {
	s, alice, rc := startWithStorage(t)
	data := randomBytes(12, 3<<16+500) // segments 0 to 2 whole, 3 short
	path := davPath("alice", "a.bin")
	expectStatus(t, s.Do(t, "PUT", path, &alice, nil, string(data)), http.StatusCreated, "PUT")
	ch := s.Telegram.Channels()
	var damaged int64
	for _, c := range ch {
		if msgs := s.Telegram.Messages(c.ID); len(msgs) == 1 {
			// Segment 1 is stored at bytes 65552 to 131103.
			s.Telegram.CorruptByte(c.ID, msgs[0].ID, 65552+100)
			damaged++
		}
	}
	if damaged != 1 {
		t.Fatalf("%d messages to damage, want 1", damaged)
	}

	for _, r := range []struct {
		rng  string
		want []byte
	}{
		{"bytes=0-65535", data[:1<<16]},
		{"bytes=131072-", data[2<<16:]},
		{"bytes=190000-190009", data[190000:190010]},
	} {
		status, body, err := get(t, s, alice, path, map[string]string{"Range": r.rng})
		if status != http.StatusPartialContent || err != nil || !bytes.Equal(body, r.want) {
			t.Errorf("GET %s of undamaged segments: status %d, err %v, %d bytes; want 206 and the %d bytes written", r.rng, status, err, len(body), len(r.want))
		}
	}

	if status, body, _ := get(t, s, alice, path, map[string]string{"Range": "bytes=70000-70009"}); status != http.StatusInternalServerError || bytes.Contains(body, data[70000:70010]) {
		t.Errorf("GET of a range in the damaged segment: status %d, want 500 and none of its bytes", status)
	}
	status, body, err := get(t, s, alice, path, nil)
	if status != http.StatusOK || err == nil || len(body) > 1<<16 || !bytes.Equal(body, data[:len(body)]) {
		t.Errorf("GET of the whole file: status %d, read error %v, %d bytes; want 200 and the connection broken after at most the first segment",
			status, err, len(body))
	}
	if _, err := rc.Run("cat", "alice:a.bin"); err == nil {
		t.Error("rclone cat of the damaged file succeeded")
	}
	if _, err := rc.Run("cat", "--offset", "70000", "--count", "10", "alice:a.bin"); err == nil {
		t.Error("rclone cat of a range in the damaged segment succeeded")
	}
}

func TestContentIsEncryptedInTelegramByDefaultAndReadsBackAsWritten(t *testing.T) {
	s, _, rc := startWithStorage(t)
	data := randomBytes(11, 200<<10+123) // three 64 KiB segments and a short one
	local := writeLocal(t, map[string][]byte{"film.mkv": data})

	rc.MustRun(t, "copy", local, "alice:media")

	stored := storedMessages(s)
	if len(stored) != 1 {
		t.Fatalf("the channels hold %d messages, want 1", len(stored))
	}
	if len(stored[0]) != len(data)+4*16 {
		t.Errorf("Telegram stores %d bytes, want the %d of the file plus 16 for each of its 4 segments", len(stored[0]), len(data))
	}
	if bytes.Contains(stored[0], data[:256]) || bytes.Contains(stored[0], data[len(data)-256:]) {
		t.Error("Telegram stores the file's bytes as they are")
	}
	rc.MustRun(t, "check", "--download", local, "alice:media")
	rc.MustRun(t, "check", local, "alice:media")
	if got, want := sha1sums(t, rc.MustRun(t, "sha1sum", "alice:media"))["film.mkv"], fmt.Sprintf("%x", sha1.Sum(data)); got != want {
		t.Errorf("server reports SHA-1 %s, want the file's %s", got, want)
	}
	if e := lsjson(t, rc, "alice:media"); len(e) != 1 || e[0].Size != int64(len(data)) {
		t.Errorf("listing %+v, want film.mkv of %d bytes", e, len(data))
	}
}

func TestTurningEncryptionOffAffectsOnlyNewFiles(t *testing.T) {
	s, _, rc := startWithStorage(t, withSliceSize(testSliceSize))
	encrypted := writeLocal(t, map[string][]byte{"old.bin": randomBytes(13, 2*testSliceBytes+100)})
	rc.MustRun(t, "copy", encrypted, "alice:old")

	s.Restart(t, func(c *config.Config) { c.Encryption.Enabled = false })
	data := randomBytes(14, 300<<10)
	plain := writeLocal(t, map[string][]byte{"new.bin": data})
	rc.MustRun(t, "copy", plain, "alice:new")

	stored := storedMessages(s)
	if len(stored) != 4 {
		t.Fatalf("the channels hold %d messages, want 3 slices of old.bin and 1 of new.bin", len(stored))
	}
	if !slices.ContainsFunc(stored, func(m []byte) bool { return bytes.Equal(m, data) }) {
		t.Error("with encryption off, no message holds new.bin as it is")
	}
	rc.MustRun(t, "check", "--download", encrypted, "alice:old")
	rc.MustRun(t, "check", "--download", plain, "alice:new")

	// Turned on again, both formats are still read as they were written.
	s.Restart(t, func(c *config.Config) { c.Encryption.Enabled = true })
	rc.MustRun(t, "check", "--download", encrypted, "alice:old")
	rc.MustRun(t, "check", "--download", plain, "alice:new")
}

// spoolContent returns the content of every file in the server's spool, one
// after the other.
func spoolContent(t *testing.T, s *gramdavtest.Server) []byte {
	t.Helper()
	var all []byte
	filepath.WalkDir(s.Config.Upload.SpoolDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // files come and go while it walks
		}
		if b, err := os.ReadFile(p); err == nil {
			all = append(all, b...)
		}
		return nil
	})
	return all
}

func TestTheSpoolOfEncryptedUploadsHoldsNoPlaintext(t *testing.T) {
	s, alice, _ := startWithStorage(t, withSliceSize(testSliceSize))
	var held atomic.Bool
	held.Store(true)
	release := make(chan struct{})
	letGo := sync.OnceFunc(func() { held.Store(false); close(release) })
	t.Cleanup(letGo)
	holdSendDocument(s, held.Load, release)
	// A chunked upload of a slice and a half and a plain PUT, both waiting
	// for Telegram, with all they received in the spool.
	chunked := randomBytes(21, testSliceBytes+testSliceBytes/2+1000)
	expectStatus(t, s.Do(t, "MKCOL", uploadPath("alice", "up", ""), &alice, nil, ""), http.StatusCreated, "MKCOL")
	expectStatus(t, s.Do(t, "PUT", uploadPath("alice", "up", chunk(0, len(chunked)-1)), &alice, nil, string(chunked)),
		http.StatusCreated, "PUT chunk")
	plain := randomBytes(22, 1<<20+77)
	putDone := putAsync(s, alice, davPath("alice", "plain.bin"), plain)
	eventually(t, "the spool holds what both uploads received", func() bool {
		n, _ := spoolBytes(s)
		return n >= int64(len(chunked)+len(plain)-2<<16)
	})

	spool := spoolContent(t, s)
	for name, data := range map[string][]byte{"chunked upload": chunked, "plain PUT": plain} {
		for off := 0; off+64 <= len(data); off += 1 << 16 {
			if bytes.Contains(spool, data[off:off+64]) {
				t.Errorf("the spool holds the %s's bytes at offset %d as they are", name, off)
				break
			}
		}
	}

	letGo()
	if status := <-putDone; status != http.StatusCreated {
		t.Errorf("plain PUT: status %d, want 201", status)
	}
	expectStatus(t, moveUpload(t, s, alice, "up", "chunked.bin", nil), http.StatusCreated, "MOVE")
	for name, data := range map[string][]byte{"chunked.bin": chunked, "plain.bin": plain} {
		if got := s.Do(t, "GET", davPath("alice", name), &alice, nil, ""); got.Body != string(data) {
			t.Errorf("GET %s returns %d bytes that differ from the %d written", name, len(got.Body), len(data))
		}
	}
	expectEmptySpool(t, s)
}
