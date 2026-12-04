package e2e

import (
	"io/fs"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gramdav/internal/gramdavtest"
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
