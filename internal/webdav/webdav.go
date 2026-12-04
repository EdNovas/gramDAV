// Package webdav serves the directory tree over WebDAV at
// /dav/files/<user>/, speaking the Nextcloud dialect that rclone's
// `vendor = nextcloud` mode expects (ADR-0004).
//
// Every request authenticates with HTTP Basic as an access credential, and
// <user> in the path must be that credential's name. All credentials see the
// same tree. Read-only credentials may only use GET, HEAD, OPTIONS and
// PROPFIND; every other method gets 403.
//
// File content lives in Telegram (gramdav/internal/content): PUT stores it
// and answers once it is stored, GET and HEAD read it with byte ranges.
//
// /dav/uploads/<user>/ (Nextcloud chunked upload) answers 501 until ticket 05
// implements it.
package webdav

import (
	"encoding/xml"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gramdav/internal/channel"
	"gramdav/internal/content"
	"gramdav/internal/credential"
	"gramdav/internal/telegram"
	"gramdav/internal/tree"
)

// Handler is the WebDAV endpoint.
type Handler struct {
	Tree        *tree.Store
	Content     *content.Store
	Credentials *credential.Store
	// Quota is the total capacity reported to clients, in bytes.
	Quota int64
	// MaxPutSize is the largest file a plain PUT may store, in bytes.
	MaxPutSize int64
	Log        *slog.Logger
}

// request is one authenticated WebDAV request.
type request struct {
	w    http.ResponseWriter
	r    *http.Request
	cred credential.Credential
	path davPath
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	user := h.serve(sw, r)
	level := slog.LevelDebug
	if sw.status >= 500 {
		level = slog.LevelWarn
	}
	h.Log.Log(r.Context(), level, "webdav request",
		"method", r.Method, "path", r.URL.EscapedPath(), "status", sw.status,
		"credential", user, "duration", time.Since(start))
}

// serve handles the request and returns the authenticated credential name.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request) string {
	p, ok, err := parseDAVPath(r.URL.EscapedPath())
	if !ok {
		http.NotFound(w, r)
		return ""
	}
	name, password, hasAuth := r.BasicAuth()
	if !hasAuth {
		unauthorized(w)
		return ""
	}
	cred, aerr := h.Credentials.Authenticate(r.Context(), name, password)
	if errors.Is(aerr, credential.ErrUnauthorized) {
		unauthorized(w)
		return ""
	}
	if aerr != nil {
		h.internalError(w, r, aerr)
		return ""
	}
	if p.user != cred.Name {
		http.Error(w, "the path's user name does not match the access credential", http.StatusForbidden)
		return cred.Name
	}
	if cred.ReadOnly && !isReadMethod(r.Method) {
		http.Error(w, "this access credential is read-only", http.StatusForbidden)
		return cred.Name
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return cred.Name
	}
	if p.space == "uploads" {
		http.Error(w, "chunked upload is not implemented yet", http.StatusNotImplemented)
		return cred.Name
	}
	req := &request{w: w, r: r, cred: cred, path: p}
	switch r.Method {
	case "GET", "HEAD":
		h.get(req)
	case "OPTIONS":
		h.options(req)
	case "PROPFIND":
		h.propfind(req)
	case "MKCOL":
		h.mkcol(req)
	case "PUT":
		h.put(req)
	case "PROPPATCH":
		h.proppatch(req)
	case "PATCH":
		h.patch(req)
	case "MOVE":
		h.move(req)
	case "DELETE":
		h.delete(req)
	case "COPY":
		// v1 has no server-side copy (ticket 12). rclone then fails the copy
		// rather than falling back; copying through a mount still works.
		http.Error(w, "server-side copy is not supported", http.StatusNotImplemented)
	default:
		w.Header().Set("Allow", allowed)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
	return cred.Name
}

const allowed = "OPTIONS, GET, HEAD, PROPFIND, PROPPATCH, MKCOL, PUT, PATCH, MOVE, DELETE"

func isReadMethod(m string) bool {
	switch m {
	case "GET", "HEAD", "OPTIONS", "PROPFIND":
		return true
	}
	return false
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="gramDAV", charset="UTF-8"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func (h *Handler) internalError(w http.ResponseWriter, r *http.Request, err error) {
	h.Log.Error("webdav request failed", "method", r.Method, "path", r.URL.EscapedPath(), "err", err)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// fail answers with the status that matches an error.
func (h *Handler) fail(q *request, err error) {
	if h.failContent(q, err) {
		return
	}
	switch {
	case errors.Is(err, channel.ErrNoneWritable):
		http.Error(q.w, err.Error(), http.StatusInsufficientStorage)
	case isFloodWait(err):
		f, _ := telegram.AsFloodWait(err)
		q.w.Header().Set("Retry-After", strconv.FormatInt(int64(f.Duration.Seconds()+1), 10))
		http.Error(q.w, "Telegram asks to wait; try again later", http.StatusServiceUnavailable)
	case errors.Is(err, tree.ErrNotFound):
		http.Error(q.w, err.Error(), http.StatusNotFound)
	case errors.Is(err, tree.ErrNoParent):
		http.Error(q.w, err.Error(), http.StatusConflict)
	case errors.Is(err, tree.ErrExists), errors.Is(err, tree.ErrIsDir):
		http.Error(q.w, err.Error(), http.StatusMethodNotAllowed)
	case errors.Is(err, tree.ErrDestinationExists):
		http.Error(q.w, err.Error(), http.StatusPreconditionFailed)
	case errors.Is(err, tree.ErrRoot), errors.Is(err, tree.ErrIntoItself):
		http.Error(q.w, err.Error(), http.StatusForbidden)
	default:
		h.internalError(q.w, q.r, err)
	}
}

func isFloodWait(err error) bool {
	_, ok := telegram.AsFloodWait(err)
	return ok
}

func (h *Handler) options(q *request) {
	q.w.Header().Set("DAV", "1")
	q.w.Header().Set("Allow", allowed)
	q.w.WriteHeader(http.StatusOK)
}

func (h *Handler) propfind(q *request) {
	depth := q.r.Header.Get("Depth")
	if depth != "0" && depth != "1" {
		q.w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		q.w.WriteHeader(http.StatusForbidden)
		q.w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>` + "\n" +
			`<d:error xmlns:d="DAV:"><d:propfind-finite-depth/></d:error>` + "\n"))
		return
	}
	names, err := parsePropfind(q.r.Body)
	if err != nil {
		http.Error(q.w, "malformed PROPFIND body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var (
		node     tree.Node
		children []tree.Node
	)
	if depth == "0" {
		node, err = h.Tree.Stat(q.r.Context(), q.path.path)
	} else {
		node, children, err = h.Tree.List(q.r.Context(), q.path.path)
	}
	if err != nil {
		h.fail(q, err)
		return
	}
	qt := &quota{total: h.Quota, usage: func() (int64, error) { return h.Tree.Usage(q.r.Context()) }}
	ms := newMultistatus()
	add := func(p tree.Path, n tree.Node) error {
		found, missing, err := nodeProps(n, names, qt)
		if err != nil {
			return err
		}
		ms.response(href(q.path.user, p, n.IsDir),
			propstat{status: http.StatusOK, props: found},
			propstat{status: http.StatusNotFound, props: missing})
		return nil
	}
	if err := add(q.path.path, node); err != nil {
		h.fail(q, err)
		return
	}
	for _, c := range children {
		if err := add(append(q.path.path[:len(q.path.path):len(q.path.path)], c.Name), c); err != nil {
			h.fail(q, err)
			return
		}
	}
	ms.send(q.w)
}

// proppatch supports one property: setting DAV:lastmodified, the
// modification time. Like RFC 4918 requires, it applies all or nothing: if
// any property cannot be changed, none is.
func (h *Handler) proppatch(q *request) {
	var body propertyUpdate
	if err := xml.NewDecoder(q.r.Body).Decode(&body); err != nil {
		http.Error(q.w, "malformed PROPPATCH body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var (
		mtime    time.Time
		accepted []prop
		refused  []prop
		conflict []prop
	)
	for _, set := range body.Set {
		for _, p := range set.Prop.Props {
			if p.XMLName != propLastModifiedSet {
				refused = append(refused, prop{name: p.XMLName})
				continue
			}
			t, ok := parseUnixTime(strings.TrimSpace(p.Value))
			if !ok {
				conflict = append(conflict, prop{name: p.XMLName})
				continue
			}
			mtime = t
			accepted = append(accepted, prop{name: p.XMLName})
		}
	}
	for _, rm := range body.Remove {
		for _, p := range rm.Prop.Props {
			refused = append(refused, prop{name: p.XMLName})
		}
	}

	ms := newMultistatus()
	ref := q.r.URL.EscapedPath()
	if len(refused) > 0 || len(conflict) > 0 {
		ms.response(ref,
			propstat{status: http.StatusForbidden, props: refused},
			propstat{status: http.StatusConflict, props: conflict},
			propstat{status: http.StatusFailedDependency, props: accepted})
		ms.send(q.w)
		return
	}
	if len(accepted) > 0 {
		if err := h.Tree.SetModTime(q.r.Context(), q.path.path, mtime); err != nil {
			h.fail(q, err)
			return
		}
	} else if _, err := h.Tree.Stat(q.r.Context(), q.path.path); err != nil {
		h.fail(q, err)
		return
	}
	ms.response(ref, propstat{status: http.StatusOK, props: accepted})
	ms.send(q.w)
}

// parseUnixTime parses Unix seconds, possibly fractional.
func parseUnixTime(v string) (time.Time, bool) {
	sec, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return time.Time{}, false
	}
	whole, frac := math.Modf(sec)
	return time.Unix(int64(whole), int64(frac*1e9)), true
}

// patch implements only Nextcloud's checksum recalculation, PATCH with
// X-Recalculate-Hash: sha1, which answers with the file's checksum in the
// OC-Checksum header. rclone's nextcloud mode calls it after every upload and
// modification time change that leaves it without a checksum.
func (h *Handler) patch(q *request) {
	algo := q.r.Header.Get("X-Recalculate-Hash")
	if algo == "" {
		http.Error(q.w, "PATCH is only supported with X-Recalculate-Hash", http.StatusNotImplemented)
		return
	}
	if !strings.EqualFold(algo, "sha1") {
		http.Error(q.w, "only X-Recalculate-Hash: sha1 is supported", http.StatusBadRequest)
		return
	}
	n, err := h.Tree.Stat(q.r.Context(), q.path.path)
	if err != nil {
		h.fail(q, err)
		return
	}
	if n.IsDir {
		http.Error(q.w, "directories have no checksum", http.StatusMethodNotAllowed)
		return
	}
	sum, ok := sha1Of(n)
	if !ok {
		http.Error(q.w, "the checksum of this file is unknown", http.StatusNotImplemented)
		return
	}
	q.w.Header().Set("OC-Checksum", "SHA1:"+sum)
	q.w.WriteHeader(http.StatusOK)
}

// move renames or moves a file or directory. Overwrite defaults to T.
func (h *Handler) move(q *request) {
	dst, ok := h.destination(q)
	if !ok {
		return
	}
	overwrite := true
	switch q.r.Header.Get("Overwrite") {
	case "", "T":
	case "F":
		overwrite = false
	default:
		http.Error(q.w, "Overwrite must be T or F", http.StatusBadRequest)
		return
	}
	replaced, err := h.Tree.Move(q.r.Context(), q.path.path, dst, overwrite)
	if err != nil {
		h.fail(q, err)
		return
	}
	if replaced {
		q.w.WriteHeader(http.StatusNoContent)
	} else {
		q.w.WriteHeader(http.StatusCreated)
	}
}

// destination parses the Destination header. It must name a path under the
// same /dav/files/<user>/ as the request; scheme and host are not checked
// because a reverse proxy may rewrite them.
func (h *Handler) destination(q *request) (tree.Path, bool) {
	raw := q.r.Header.Get("Destination")
	if raw == "" {
		http.Error(q.w, "Destination header is required", http.StatusBadRequest)
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		http.Error(q.w, "malformed Destination header", http.StatusBadRequest)
		return nil, false
	}
	p, ok, err := parseDAVPath(u.EscapedPath())
	if !ok || p.space != "files" || p.user != q.cred.Name {
		http.Error(q.w, "Destination must be under "+href(q.cred.Name, nil, true), http.StatusForbidden)
		return nil, false
	}
	if err != nil {
		http.Error(q.w, "malformed Destination path", http.StatusBadRequest)
		return nil, false
	}
	return p.path, true
}

// delete removes a file, or a directory with everything in it, in one
// statement; the content of the files stays restorable for the retention
// period. rclone also sends DELETE after a failed plain PUT overwrite: it is
// carried out like any other (spec), and `gramdav restore` brings the old
// content back.
func (h *Handler) delete(q *request) {
	if err := h.Tree.Delete(q.r.Context(), q.path.path); err != nil {
		h.fail(q, err)
		return
	}
	q.w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) mkcol(q *request) {
	if hasBody(q.r) {
		http.Error(q.w, "MKCOL with a body is not supported", http.StatusUnsupportedMediaType)
		return
	}
	if err := h.Tree.Mkdir(q.r.Context(), q.path.path, time.Now()); err != nil {
		h.fail(q, err)
		return
	}
	q.w.WriteHeader(http.StatusCreated)
}

// ocMtime returns the modification time a client sent in X-OC-Mtime (Unix
// seconds, possibly fractional), or the current time.
func ocMtime(r *http.Request) (time.Time, bool) {
	if t, ok := parseUnixTime(r.Header.Get("X-OC-Mtime")); ok {
		return t, true
	}
	return time.Now(), false
}

// hasBody reports whether the request carries a non-empty body.
func hasBody(r *http.Request) bool {
	if r.ContentLength > 0 {
		return true
	}
	if r.ContentLength == 0 {
		return false
	}
	var b [1]byte
	n, _ := r.Body.Read(b[:])
	return n > 0
}

// statusWriter records the status code for the request log.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
