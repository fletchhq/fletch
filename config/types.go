package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const redacted = "[REDACTED]"

// Secret holds a sensitive string. Every way of printing or encoding it
// (String, GoString, MarshalJSON, MarshalText, MarshalYAML, LogValue) gives
// "[REDACTED]" when it is set and "" when it is empty, so neither the value
// nor its length leaks. Expose returns the value.
type Secret struct {
	// A pointer, so fmt prints an address rather than the value even when a
	// Secret sits in an unexported field.
	p *string
}

// NewSecret wraps s. An empty s gives the zero Secret.
func NewSecret(s string) Secret {
	if s == "" {
		return Secret{}
	}
	return Secret{p: &s}
}

// Expose returns the secret value.
func (s Secret) Expose() string {
	if s.p == nil {
		return ""
	}
	return *s.p
}

// IsEmpty reports whether the secret is empty.
func (s Secret) IsEmpty() bool { return s.p == nil || *s.p == "" }

func (s Secret) masked() string {
	if s.IsEmpty() {
		return ""
	}
	return redacted
}

func (s Secret) String() string { return s.masked() }

// GoString returns the masked value, quoted.
func (s Secret) GoString() string { return strconv.Quote(s.masked()) }

// LogValue logs the masked value.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.masked()) }

// MarshalText encodes the masked value.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.masked()), nil }

// MarshalJSON encodes the masked value as a JSON string.
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(strconv.Quote(s.masked())), nil }

// MarshalYAML encodes the masked value.
func (s Secret) MarshalYAML() (any, error) { return s.masked(), nil }

// UnmarshalText sets s to the text.
func (s *Secret) UnmarshalText(b []byte) error { *s = NewSecret(string(b)); return nil }

// UnmarshalYAML sets s to a YAML scalar.
func (s *Secret) UnmarshalYAML(n *yaml.Node) error { return unmarshalScalar(n, s) }

// Duration is a time.Duration that also accepts d (24h) and w (7d) units,
// as in "7d" or "1d12h".
type Duration time.Duration

// Duration returns d as a time.Duration.
func (d Duration) Duration() time.Duration { return time.Duration(d) }

func (d Duration) String() string { return time.Duration(d).String() }

// MarshalText encodes d in time.Duration form.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalText parses d with ParseDuration.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// UnmarshalYAML parses a YAML scalar with ParseDuration.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error { return unmarshalScalar(n, d) }

// ParseDuration parses a Go duration that may also use d and w units.
func ParseDuration(s string) (time.Duration, error) {
	in := strings.TrimSpace(s)
	if !strings.ContainsAny(in, "dw") {
		return time.ParseDuration(in)
	}
	rest, neg := in, false
	if rest != "" && (rest[0] == '-' || rest[0] == '+') {
		neg = rest[0] == '-'
		rest = rest[1:]
	}
	if rest == "" {
		return 0, fmt.Errorf("config: invalid duration %q", s)
	}
	var total float64
	for rest != "" {
		i := 0
		for i < len(rest) && (rest[i] == '.' || rest[i] >= '0' && rest[i] <= '9') {
			i++
		}
		j := i
		for j < len(rest) && !(rest[j] == '.' || rest[j] >= '0' && rest[j] <= '9') {
			j++
		}
		num, unit := rest[:i], rest[i:j]
		rest = rest[j:]
		if num == "" || unit == "" {
			return 0, fmt.Errorf("config: invalid duration %q", s)
		}
		switch unit {
		case "d", "w":
			n, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return 0, fmt.Errorf("config: invalid duration %q", s)
			}
			day := float64(24 * time.Hour)
			if unit == "w" {
				day *= 7
			}
			total += n * day
		default:
			part, err := time.ParseDuration(num + unit)
			if err != nil {
				return 0, fmt.Errorf("config: invalid duration %q", s)
			}
			total += float64(part)
		}
		if total > math.MaxInt64 {
			return 0, fmt.Errorf("config: duration %q overflows", s)
		}
	}
	if neg {
		total = -total
	}
	return time.Duration(total), nil
}

// Bytes is a byte count. It parses a plain number of bytes or a number
// with a case-insensitive unit: B; KB, MB, GB, TB (powers of 1000); KiB,
// MiB, GiB, TiB (powers of 1024). "1.5GB" and "512KiB" are valid.
type Bytes int64

var byteUnits = map[string]float64{
	"": 1, "b": 1,
	"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40,
}

// ParseBytes parses a byte count such as "10MB" or "512KiB".
func ParseBytes(s string) (Bytes, error) {
	in := strings.TrimSpace(s)
	i := 0
	for i < len(in) && (in[i] == '.' || in[i] >= '0' && in[i] <= '9') {
		i++
	}
	mult, ok := byteUnits[strings.ToLower(strings.TrimSpace(in[i:]))]
	if !ok || i == 0 {
		return 0, fmt.Errorf("config: invalid byte size %q", s)
	}
	n, err := strconv.ParseFloat(in[:i], 64)
	if err != nil {
		return 0, fmt.Errorf("config: invalid byte size %q", s)
	}
	v := n * mult
	if v >= math.MaxInt64 {
		return 0, fmt.Errorf("config: byte size %q overflows", s)
	}
	return Bytes(v), nil
}

// String prints the largest exact IEC unit, else the largest exact SI unit,
// else plain bytes.
func (b Bytes) String() string {
	for _, u := range []struct {
		name string
		size int64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}} {
		if b != 0 && int64(b)%u.size == 0 {
			return strconv.FormatInt(int64(b)/u.size, 10) + u.name
		}
	}
	return strconv.FormatInt(int64(b), 10) + "B"
}

// MarshalText encodes b in its String form.
func (b Bytes) MarshalText() ([]byte, error) { return []byte(b.String()), nil }

// UnmarshalText parses b with ParseBytes.
func (b *Bytes) UnmarshalText(t []byte) error {
	v, err := ParseBytes(string(t))
	if err != nil {
		return err
	}
	*b = v
	return nil
}

// UnmarshalYAML parses a YAML scalar with ParseBytes.
func (b *Bytes) UnmarshalYAML(n *yaml.Node) error { return unmarshalScalar(n, b) }

// URL is an absolute URL. Unmarshaling fails when the text does not parse
// or has no scheme; empty text gives the zero URL. Every printed form
// (String, GoString, MarshalText, so JSON and YAML, and LogValue) masks
// the password as Redacted does; Expose returns the full URL, such as a
// DSN to connect with.
type URL struct {
	url.URL
}

// ParseURL parses an absolute URL.
func ParseURL(s string) (URL, error) {
	if s == "" {
		return URL{}, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return URL{}, fmt.Errorf("config: invalid URL: %w", err)
	}
	if u.Scheme == "" {
		return URL{}, errors.New("config: invalid URL: missing scheme")
	}
	return URL{*u}, nil
}

// IsZero reports whether no URL is set.
func (u URL) IsZero() bool { return u.URL == url.URL{} }

// Expose returns the URL with its password.
func (u URL) Expose() string {
	if u.IsZero() {
		return ""
	}
	return u.URL.String()
}

// String is Redacted, so fmt never prints the password.
func (u URL) String() string { return u.Redacted() }

// GoString returns the redacted URL, quoted.
func (u URL) GoString() string { return strconv.Quote(u.Redacted()) }

// Redacted is the URL with any password replaced by "xxxxx".
func (u URL) Redacted() string {
	if u.IsZero() {
		return ""
	}
	return u.URL.Redacted()
}

// LogValue logs the redacted URL.
func (u URL) LogValue() slog.Value { return slog.StringValue(u.Redacted()) }

// MarshalText encodes the redacted URL.
func (u URL) MarshalText() ([]byte, error) { return []byte(u.Redacted()), nil }

// UnmarshalText parses u with ParseURL.
func (u *URL) UnmarshalText(b []byte) error {
	v, err := ParseURL(string(b))
	if err != nil {
		return err
	}
	*u = v
	return nil
}

// UnmarshalYAML parses a YAML scalar with ParseURL.
func (u *URL) UnmarshalYAML(n *yaml.Node) error { return unmarshalScalar(n, u) }

func unmarshalScalar(n *yaml.Node, into interface{ UnmarshalText([]byte) error }) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("config: line %d: expected a scalar", n.Line)
	}
	return into.UnmarshalText([]byte(n.Value))
}
