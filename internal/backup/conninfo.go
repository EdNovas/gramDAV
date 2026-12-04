package backup

import (
	"net/url"
	"strings"
)

// splitPassword takes the password out of a PostgreSQL connection string,
// in URL or key=value form, so that it can go to pg_dump in PGPASSWORD
// rather than on its command line, which every local user can read. A
// string it cannot parse is returned unchanged, for pg_dump to complain about.
func splitPassword(conn string) (rest, password string) {
	if strings.HasPrefix(conn, "postgres://") || strings.HasPrefix(conn, "postgresql://") {
		return splitURLPassword(conn)
	}
	return splitKeywordPassword(conn)
}

func splitURLPassword(conn string) (string, string) {
	u, err := url.Parse(conn)
	if err != nil {
		return conn, ""
	}
	var password string
	if u.User != nil {
		if p, ok := u.User.Password(); ok {
			password = p
			u.User = url.User(u.User.Username())
		}
	}
	if q := u.Query(); q.Has("password") {
		password = q.Get("password")
		q.Del("password")
		u.RawQuery = q.Encode()
	}
	return u.String(), password
}

// splitKeywordPassword handles libpq's key=value form: pairs separated by
// whitespace, whitespace allowed around =, values either single-quoted or
// bare, with backslash escaping the next character in both.
func splitKeywordPassword(conn string) (string, string) {
	var kept []string
	var password string
	i, n := 0, len(conn)
	skipSpace := func() {
		for i < n && isSpace(conn[i]) {
			i++
		}
	}
	for {
		skipSpace()
		if i == n {
			break
		}
		start := i
		for i < n && conn[i] != '=' && !isSpace(conn[i]) {
			i++
		}
		key := conn[start:i]
		skipSpace()
		if i == n || conn[i] != '=' || key == "" {
			return conn, ""
		}
		i++
		skipSpace()
		var value strings.Builder
		quoted := i < n && conn[i] == '\''
		if quoted {
			i++
		}
		closed := !quoted
		for i < n {
			c := conn[i]
			if c == '\\' && i+1 < n {
				value.WriteByte(conn[i+1])
				i += 2
				continue
			}
			if quoted && c == '\'' {
				i++
				closed = true
				break
			}
			if !quoted && isSpace(c) {
				break
			}
			value.WriteByte(c)
			i++
		}
		if !closed {
			return conn, ""
		}
		if key == "password" {
			password = value.String()
		} else {
			kept = append(kept, conn[start:i])
		}
	}
	return strings.Join(kept, " "), password
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}
