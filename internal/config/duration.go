package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Duration is a length of time. In the config file it is written as a string
// such as "6h", "90m" or "14d": Go duration syntax (h, m, s, ms) plus d for
// days of 24 hours, which may lead ("1d12h").
type Duration time.Duration

// ParseDuration parses a duration such as "14d" or "6h".
func ParseDuration(s string) (Duration, error) {
	orig := strings.TrimSpace(s)
	s = orig
	var days time.Duration
	if i := strings.IndexByte(s, 'd'); i >= 0 {
		n, err := strconv.ParseUint(s[:i], 10, 16)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: want a length of time such as 6h, 90m or 14d", orig)
		}
		days, s = time.Duration(n)*24*time.Hour, s[i+1:]
		if s == "" {
			return Duration(days), nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid duration %q: want a length of time such as 6h, 90m or 14d", orig)
	}
	return Duration(days + d), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(text []byte) error {
	v, err := ParseDuration(string(text))
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// MarshalText implements encoding.TextMarshaler, in Go duration syntax so that
// the value round-trips exactly.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// String writes whole days as "14d" and anything else in Go duration syntax.
func (d Duration) String() string {
	const day = 24 * time.Hour
	if v := time.Duration(d); v != 0 && v%day == 0 {
		return strconv.FormatInt(int64(v/day), 10) + "d"
	}
	return time.Duration(d).String()
}
