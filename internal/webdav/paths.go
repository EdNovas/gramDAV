package webdav

import (
	"errors"
	"net/url"
	"strings"

	"gramdav/internal/tree"
)

// davPath is a parsed request path /dav/<space>/<user>/<path...>.
type davPath struct {
	space string // "files" or "uploads"
	user  string
	path  tree.Path
}

var errBadPath = errors.New("malformed path")

// parseDAVPath parses an escaped URL path. ok is false when the path is not
// under /dav/files/<user> or /dav/uploads/<user>.
func parseDAVPath(escaped string) (p davPath, ok bool, err error) {
	rest, found := strings.CutPrefix(escaped, "/dav/")
	if !found {
		return davPath{}, false, nil
	}
	space, rest, _ := strings.Cut(rest, "/")
	if space != "files" && space != "uploads" {
		return davPath{}, false, nil
	}
	user, rest, _ := strings.Cut(rest, "/")
	if p.user, err = url.PathUnescape(user); err != nil || p.user == "" {
		return davPath{}, false, nil
	}
	p.space = space
	p.path, err = parseComponents(rest)
	return p, true, err
}

// parseComponents splits an escaped path into unescaped components. Empty
// components (doubled or trailing slashes) are ignored; ".", ".." and names
// that contain "/" or NUL once unescaped are rejected.
func parseComponents(escaped string) (tree.Path, error) {
	p := tree.Path{}
	for _, seg := range strings.Split(escaped, "/") {
		if seg == "" {
			continue
		}
		name, err := url.PathUnescape(seg)
		if err != nil || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return nil, errBadPath
		}
		p = append(p, name)
	}
	return p, nil
}

// href is the escaped URL path of p as seen by user; directories end in "/".
func href(user string, p tree.Path, isDir bool) string {
	var b strings.Builder
	b.WriteString("/dav/files/")
	b.WriteString(url.PathEscape(user))
	for _, c := range p {
		b.WriteByte('/')
		b.WriteString(url.PathEscape(c))
	}
	if isDir {
		b.WriteByte('/')
	}
	return b.String()
}
