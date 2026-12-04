// Package webdav serves the directory tree over WebDAV at
// /dav/files/<user>/, speaking the Nextcloud dialect that rclone's
// `vendor = nextcloud` mode expects (ADR-0004).
//
// Every request authenticates with HTTP Basic as an access credential, and
// <user> in the path must be that credential's name. All credentials see the
// same tree. Read-only credentials may only use GET, HEAD, OPTIONS and
// PROPFIND; every other method gets 403.
//
// /dav/uploads/<user>/ (Nextcloud chunked upload) answers 501 until ticket 05
// implements it.
package webdav

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"gramdav/internal/credential"
	"gramdav/internal/tree"
)

// Handler is the WebDAV endpoint.
type Handler struct {
	Tree        *tree.Store
	Credentials *credential.Store
	// Quota is the total capacity reported to clients, in bytes.
	Quota int64
	Log   *slog.Logger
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
	case "OPTIONS":
		h.options(req)
	case "PROPFIND":
		h.propfind(req)
	case "MKCOL":
		h.mkcol(req)
	default:
		w.Header().Set("Allow", allowed)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
	return cred.Name
}

const allowed = "OPTIONS, PROPFIND, MKCOL"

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

// fail answers with the status that matches a tree error.
func (h *Handler) fail(q *request, err error) {
	switch {
	case errors.Is(err, tree.ErrNotFound):
		http.Error(q.w, err.Error(), http.StatusNotFound)
	case errors.Is(err, tree.ErrNoParent):
		http.Error(q.w, err.Error(), http.StatusConflict)
	case errors.Is(err, tree.ErrExists):
		http.Error(q.w, err.Error(), http.StatusMethodNotAllowed)
	default:
		h.internalError(q.w, q.r, err)
	}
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
	ms := newMultistatus()
	add := func(p tree.Path, n tree.Node) {
		found, missing := nodeProps(n, names)
		ms.response(href(q.path.user, p, n.IsDir),
			propstat{status: http.StatusOK, props: found},
			propstat{status: http.StatusNotFound, props: missing})
	}
	add(q.path.path, node)
	for _, c := range children {
		add(append(q.path.path[:len(q.path.path):len(q.path.path)], c.Name), c)
	}
	ms.send(q.w)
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
