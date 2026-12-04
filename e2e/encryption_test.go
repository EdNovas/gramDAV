package e2e

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"slices"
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
