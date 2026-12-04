package webdav

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"

	"gramdav/internal/content"
	"gramdav/internal/tree"
)

// uploads serves Nextcloud chunked upload (ADR-0004) under
// /dav/uploads/<user>/, the way rclone's nextcloud mode uses it:
//
//	MKCOL  <dir>/              starts an upload
//	PUT    <dir>/<first>-<last> sends a chunk: the file's bytes first to last
//	                           (inclusive), both 15 decimal digits
//	MOVE   <dir>/.file         commits the upload to the Destination
//	DELETE <dir>/              cancels it
//
// A chunk is acknowledged once it is in the spool. The MOVE answers 423
// while Telegram has not confirmed every slice (rclone retries with
// backoff), and 409 when there is no such upload: never 404, which rclone
// takes for success after a 423, and then deletes the file it overwrote.
func (h *Handler) uploads(q *request) {
	p := q.path.path
	ctx := q.r.Context()
	switch {
	case len(p) == 1 && q.r.Method == "MKCOL":
		if err := h.Content.BeginUpload(ctx, q.path.user, p[0]); err != nil {
			h.failUpload(q, err)
			return
		}
		q.w.WriteHeader(http.StatusCreated)
	case len(p) == 1 && q.r.Method == "DELETE":
		err := h.Content.CancelUpload(ctx, q.path.user, p[0])
		if errors.Is(err, content.ErrNoUpload) {
			http.Error(q.w, err.Error(), http.StatusNotFound)
			return
		}
		if err != nil {
			h.failUpload(q, err)
			return
		}
		q.w.WriteHeader(http.StatusNoContent)
	case len(p) == 2 && q.r.Method == "PUT":
		h.putChunk(q, p[0], p[1])
	case len(p) == 2 && p[1] == ".file" && q.r.Method == "MOVE":
		h.finishUpload(q, p[0])
	default:
		http.Error(q.w, "chunked uploads support MKCOL and DELETE of an upload directory, PUT of chunks and MOVE of .file",
			http.StatusMethodNotAllowed)
	}
}

// chunkName is the name rclone gives a chunk: its first and last byte.
var chunkName = regexp.MustCompile(`^([0-9]{15})-([0-9]{15})$`)

func (h *Handler) putChunk(q *request, upload, name string) {
	m := chunkName.FindStringSubmatch(name)
	if m == nil {
		http.Error(q.w, "a chunk's name must be its first and last byte offset, 15 digits each: 000000000000000-000000067108863",
			http.StatusBadRequest)
		return
	}
	first, _ := strconv.ParseInt(m[1], 10, 64)
	last, _ := strconv.ParseInt(m[2], 10, 64)
	if last < first {
		http.Error(q.w, "a chunk's last byte cannot come before its first", http.StatusBadRequest)
		return
	}
	if n := q.r.ContentLength; n >= 0 && n != last-first+1 {
		http.Error(q.w, "the chunk's length does not match its name", http.StatusBadRequest)
		return
	}
	if err := h.Content.WriteChunk(q.r.Context(), q.path.user, upload, first, last, q.r.Body); err != nil {
		h.failUpload(q, err)
		return
	}
	q.w.WriteHeader(http.StatusCreated)
}

func (h *Handler) finishUpload(q *request, upload string) {
	dst, ok := h.destination(q)
	if !ok {
		return
	}
	want, ok := parseOCChecksum(q.r.Header.Get("OC-Checksum"))
	if !ok {
		http.Error(q.w, "malformed OC-Checksum header", http.StatusBadRequest)
		return
	}
	mtime, fromClient := ocMtime(q.r)
	created, err := h.Content.FinishUpload(q.r.Context(), q.path.user, upload, dst, mtime, want)
	if err != nil {
		if errors.Is(err, tree.ErrNotFound) {
			// Never 404 for a MOVE of an upload; see uploads.
			err = content.ErrNoUpload
		}
		h.failUpload(q, err)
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

// failUpload answers with the status that matches an error of a chunked
// upload.
func (h *Handler) failUpload(q *request, err error) {
	switch {
	case errors.Is(err, content.ErrNoUpload), errors.Is(err, content.ErrUploadFailed),
		errors.Is(err, content.ErrUploadFinishing):
		http.Error(q.w, err.Error(), http.StatusConflict)
	case errors.Is(err, content.ErrUploadExists):
		http.Error(q.w, err.Error(), http.StatusMethodNotAllowed)
	case errors.Is(err, content.ErrChunkGap):
		http.Error(q.w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, content.ErrSpoolFull), errors.Is(err, content.ErrShuttingDown), errors.Is(err, content.ErrDailyCap):
		http.Error(q.w, err.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, content.ErrNotConfirmed):
		http.Error(q.w, err.Error(), http.StatusLocked)
	default:
		h.fail(q, err)
	}
}
