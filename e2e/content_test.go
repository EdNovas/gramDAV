package e2e

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"gramdav/internal/gramdavtest"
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
