package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a time.Duration written in YAML as a Go duration string
// ("15s", "4m", "1h30m") or as whole days with an optional remainder
// ("30d", "1d12h"). A bare number is rejected: every duration needs a unit.
type Duration time.Duration

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// String renders the value as a Go duration string.
func (d Duration) String() string { return time.Duration(d).String() }

// UnmarshalYAML parses a scalar duration.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: duration must be a string such as \"15s\" or \"30d\"", n.Line)
	}
	v, err := ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML renders the value as a Go duration string.
func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

// maxDays bounds the day prefix so the result cannot overflow.
const maxDays = 36500

// ParseDuration parses a Go duration, optionally prefixed by whole days
// ("30d", "2d6h"). Negative values are rejected.
func ParseDuration(in string) (time.Duration, error) {
	s := strings.TrimSpace(in)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	var days time.Duration
	if i := strings.IndexByte(s, 'd'); i > 0 && isDigits(s[:i]) {
		n, err := strconv.ParseInt(s[:i], 10, 64)
		if err != nil || n > maxDays {
			return 0, fmt.Errorf("duration %q: more than %d days", in, maxDays)
		}
		days = time.Duration(n) * 24 * time.Hour
		if s = s[i+1:]; s == "" {
			return days, nil
		}
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("duration %q: want a value such as \"15s\", \"4m\" or \"30d\"", in)
	}
	if v < 0 {
		return 0, fmt.Errorf("duration %q is negative", in)
	}
	return days + v, nil
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}
