package config

import (
	"fmt"
	"io"
	"log/slog"
)

// Secret holds a credential read from the environment at startup (the ARTEX
// service password, API keys, the read-only DSN). It never prints its value:
// fmt verbs, slog, JSON, YAML and text marshalling all render "[redacted]"
// ("[unset]" when empty). Call Value only where the credential is sent.
type Secret struct{ v string }

// NewSecret wraps a credential obtained outside the configuration file, for
// example a generated password during setup.
func NewSecret(v string) Secret { return Secret{v: v} }

// Value returns the credential itself.
func (s Secret) Value() string { return s.v }

// IsSet reports whether the credential is non-empty.
func (s Secret) IsSet() bool { return s.v != "" }

// String renders a placeholder, never the value.
func (s Secret) String() string {
	if s.v == "" {
		return "[unset]"
	}
	return "[redacted]"
}

// GoString keeps %#v redacted.
func (s Secret) GoString() string { return s.String() }

// Format keeps every fmt verb (%v, %+v, %s, %q, %x, …) redacted.
func (s Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

// LogValue keeps slog output redacted.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalText keeps JSON and YAML output redacted.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }
