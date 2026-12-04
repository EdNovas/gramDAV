package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Duration is a length of time. In the config file it is written as a
// string: a number of days such as "30d" or "1.5d", or a Go duration such as
// "12h" or "1h30m".
type Duration time.Duration

const day = 24 * time.Hour

// ParseDuration parses a duration such as "30d" or "12h".
func ParseDuration(s string) (Duration, error) {
	s = strings.TrimSpace(s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseFloat(strings.TrimSpace(days), 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: want days such as \"30d\" or a duration such as \"12h\"", s)
		}
		return Duration(n * float64(day)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: want days such as \"30d\" or a duration such as \"12h\"", s)
	}
	return Duration(d), nil
}

// Duration returns d as a time.Duration.
func (d Duration) Duration() time.Duration { return time.Duration(d) }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(text []byte) error {
	v, err := ParseDuration(string(text))
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// MarshalText implements encoding.TextMarshaler, as a Go duration, so that
// the value round-trips exactly.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// String writes whole days as days, such as "30d", and anything else as a
// Go duration.
func (d Duration) String() string {
	if d > 0 && time.Duration(d)%day == 0 {
		return strconv.FormatInt(int64(time.Duration(d)/day), 10) + "d"
	}
	return time.Duration(d).String()
}
