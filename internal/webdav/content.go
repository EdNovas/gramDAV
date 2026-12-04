package webdav

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"gramdav/internal/content"
	"gramdav/internal/telegram"
	"gramdav/internal/tree"
)

// put stores a file. An empty body makes an empty file, which lives only in
// the database; anything else goes to Telegram (content.Store.Put), and the
// response waits until it is stored.
func (h *Handler) put(q *request) {
	want, ok := parseOCChecksum(q.r.Header.Get("OC-Checksum"))
	if !ok {
		http.Error(q.w, "malformed OC-Checksum header", http.StatusBadRequest)
		return
	}
	mtime, fromClient := ocMtime(q.r)
	body := bufio.NewReader(q.r.Body)
	empty := q.r.ContentLength == 0
	if q.r.ContentLength < 0 {
		_, err := body.Peek(1)
		empty = errors.Is(err, io.EOF)
	}
	var (
		created bool
		err     error
	)
	if empty {
		if want != nil && !bytes.Equal(want, emptySHA1) {
			err = content.ErrChecksumMismatch
		} else {
			created, err = h.Tree.PutEmptyFile(q.r.Context(), q.path.path, mtime)
		}
	} else {
		created, err = h.Content.Put(q.r.Context(), q.path.path, mtime, body, content.PutOptions{
			Size: q.r.ContentLength, MaxSize: h.MaxPutSize, SHA1: want,
		})
	}
	if err != nil {
		h.fail(q, err)
		return
	}
	if fromClient {
		q.w.Header().Set("X-OC-Mtime", "accepted")
	}
	if created {
		q.w.WriteHeader(http.StatusCreated)
	} else {
		q.w.WriteHeader(http.StatusNoContent)
	}
}

// parseOCChecksum returns the SHA-1 in an OC-Checksum header such as
// "SHA1:da39...". Other algorithms are ignored. ok is false when the SHA-1
// is malformed.
func parseOCChecksum(v string) (sum []byte, ok bool) {
	for _, f := range strings.Fields(v) {
		algo, value, found := strings.Cut(f, ":")
		if !found || !strings.EqualFold(algo, "SHA1") {
			continue
		}
		sum, err := hex.DecodeString(value)
		if err != nil || len(sum) != 20 {
			return nil, false
		}
		return sum, true
	}
	return nil, true
}

// get serves GET and HEAD of a file, honoring a single byte range. The
// first bytes are fetched before the response headers are sent, so that a
// file that cannot be read gets an error status. A failure after that
// breaks the connection: the response is shorter than its Content-Length.
func (h *Handler) get(q *request) {
	n, err := h.Tree.Stat(q.r.Context(), q.path.path)
	if err != nil {
		h.fail(q, err)
		return
	}
	if n.IsDir {
		http.Error(q.w, "GET of a directory is not supported; use PROPFIND", http.StatusMethodNotAllowed)
		return
	}
	lastModified := n.ModTime.UTC().Format(http.TimeFormat)
	off, length, partial, ok := byteRange(q.r, n.Size, lastModified)
	if !ok {
		q.w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", n.Size))
		http.Error(q.w, "requested range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	var first []byte
	var rest io.WriterTo
	if q.r.Method == "GET" && length > 0 {
		f, err := h.Content.Open(q.r.Context(), n)
		if err != nil {
			h.fail(q, err)
			return
		}
		r := f.Reader(q.r.Context(), off, length)
		defer r.Close()
		first = make([]byte, 32<<10)
		k, err := io.ReadAtLeast(r, first, 1)
		if err != nil {
			h.fail(q, err)
			return
		}
		first, rest = first[:k], r
	}

	hdr := q.w.Header()
	hdr.Set("Accept-Ranges", "bytes")
	hdr.Set("Last-Modified", lastModified)
	hdr.Set("Content-Type", "application/octet-stream")
	hdr.Set("Content-Length", strconv.FormatInt(length, 10))
	status := http.StatusOK
	if partial {
		status = http.StatusPartialContent
		hdr.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, off+length-1, n.Size))
	}
	q.w.WriteHeader(status)
	if rest == nil {
		return
	}
	if _, err := q.w.Write(first); err != nil {
		return // the client went away
	}
	if _, err := rest.WriteTo(q.w); err != nil && q.r.Context().Err() == nil {
		h.Log.Warn("reading a file failed after its response started; breaking the connection",
			"path", q.r.URL.EscapedPath(), "err", err)
	}
}

// byteRange works out the bytes of a file of size bytes a GET asks for.
// Only a single range is served: several ranges, a malformed Range header,
// or an If-Range that does not match lastModified get the whole file
// (partial false), as RFC 9110 allows. ok is false for a range that starts
// beyond the end of a non-empty file.
func byteRange(r *http.Request, size int64, lastModified string) (off, length int64, partial, ok bool) {
	spec, found := strings.CutPrefix(r.Header.Get("Range"), "bytes=")
	if !found || strings.Contains(spec, ",") || size == 0 {
		return 0, size, false, true
	}
	if ir := r.Header.Get("If-Range"); ir != "" && ir != lastModified {
		return 0, size, false, true
	}
	first, last, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return 0, size, false, true
	}
	if first == "" {
		// The last n bytes.
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n < 0 {
			return 0, size, false, true
		}
		if n == 0 {
			return 0, 0, false, false
		}
		n = min(n, size)
		return size - n, n, true, true
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 {
		return 0, size, false, true
	}
	end := size - 1
	if last != "" {
		e, err := strconv.ParseInt(last, 10, 64)
		if err != nil || e < start {
			return 0, size, false, true
		}
		end = min(e, size-1)
	}
	if start >= size {
		return 0, 0, false, false
	}
	return start, end - start + 1, true, true
}

// failContent answers with the status that matches a content error, and
// reports whether err was one.
func (h *Handler) failContent(q *request, err error) bool {
	var be *content.BodyError
	switch {
	case errors.Is(err, content.ErrTooLarge):
		http.Error(q.w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, content.ErrChecksumMismatch):
		http.Error(q.w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, content.ErrSliceLost):
		// A damaged file stays damaged: 410, which rclone does not retry,
		// unlike 5xx.
		h.Log.Warn("read of a damaged file refused", "path", q.r.URL.EscapedPath(), "err", err)
		http.Error(q.w, err.Error()+"; `gramdav damaged` lists damaged files", http.StatusGone)
	case errors.As(err, &be):
		http.Error(q.w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, content.ErrTimeout), errors.Is(err, content.ErrNoWorker),
		errors.Is(err, content.ErrNoWorkerFree), errors.Is(err, content.ErrSpoolFull),
		errors.Is(err, content.ErrShuttingDown), errors.Is(err, content.ErrShortRead):
		http.Error(q.w, err.Error(), http.StatusServiceUnavailable)
	case isAuthLost(err):
		// The Worker is disabled now; another one may take the retry.
		http.Error(q.w, "a Worker lost its Telegram authorization; try again", http.StatusServiceUnavailable)
	case errors.Is(err, context.Canceled) && q.r.Context().Err() != nil:
		// The client went away; nobody reads this.
		q.w.WriteHeader(http.StatusServiceUnavailable)
	default:
		return false
	}
	return true
}

func isAuthLost(err error) bool {
	_, ok := telegram.AsAuthLost(err)
	return ok
}

// sha1Of returns a file's SHA-1 in hex. rclone's nextcloud mode needs one
// for every file it writes.
func sha1Of(n tree.Node) (string, bool) {
	if n.IsDir || n.SHA1 == nil {
		return "", false
	}
	return hex.EncodeToString(n.SHA1), true
}
