// Package webdav serves the directory tree over WebDAV at
// /dav/files/<user>/, speaking the Nextcloud dialect that rclone's
// `vendor = nextcloud` mode expects (ADR-0004).
package webdav

import (
	"log/slog"
	"net/http"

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

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "not implemented", http.StatusNotImplemented)
}
