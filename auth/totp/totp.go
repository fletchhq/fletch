// Package totp implements RFC 6238 time-based one-time passwords for
// two-factor sign-in: secret generation, otpauth:// provisioning URIs with an
// SVG QR code, verification with clock skew and replay protection, and
// single-use recovery codes. It depends only on the standard library.
//
//	t, _ := totp.New()
//	secret, _ := totp.GenerateSecret()
//	uri := t.URI("Acme", "ada@example.com", secret)
//	svg, _ := totp.QRCodeSVG(uri)
//
//	step, err := t.VerifyOnce(ctx, replays, userID, secret, code)
//
// Store the secret encrypted at rest; it is the second factor.
package totp

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Algorithm is the HMAC hash of a TOTP key.
type Algorithm string

// The algorithms of RFC 6238. SHA1 is the default and the only one every
// authenticator app supports.
const (
	SHA1   Algorithm = "SHA1"
	SHA256 Algorithm = "SHA256"
	SHA512 Algorithm = "SHA512"
)

// Defaults of a TOTP built by New with no options.
const (
	DefaultDigits     = 6
	DefaultPeriod     = 30 * time.Second
	DefaultSkew       = 1
	DefaultSecretSize = 20
)

var (
	// ErrInvalidCode means the code is malformed or matches no time step in
	// the skew window.
	ErrInvalidCode = errors.New("totp: invalid code")
	// ErrReplayed means the code is valid but its time step, or a later one,
	// was already used.
	ErrReplayed = errors.New("totp: code already used")
	// ErrInvalidSecret means the secret is not valid base32 or is shorter
	// than 128 bits.
	ErrInvalidSecret = errors.New("totp: invalid secret")
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateSecret returns a random 160-bit secret, base32 encoded without
// padding.
func GenerateSecret() (string, error) {
	return GenerateSecretSize(DefaultSecretSize)
}

// GenerateSecretSize returns a random secret of size bytes, base32 encoded
// without padding. size must be at least 16.
func GenerateSecretSize(size int) (string, error) {
	if size < 16 {
		return "", fmt.Errorf("totp: secret size %d is below 16 bytes", size)
	}
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return b32.EncodeToString(b), nil
}

// DecodeSecret decodes a base32 secret. Case, spaces, and padding are
// ignored.
func DecodeSecret(secret string) ([]byte, error) {
	s := strings.ToUpper(strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '=' {
			return -1
		}
		return r
	}, secret))
	key, err := b32.DecodeString(s)
	if err != nil || len(key) < 16 {
		return nil, ErrInvalidSecret
	}
	return key, nil
}

// Option configures a TOTP.
type Option func(*TOTP)

// WithAlgorithm sets the HMAC hash. The default is SHA1.
func WithAlgorithm(a Algorithm) Option { return func(t *TOTP) { t.alg = a } }

// WithDigits sets the code length, 6 or 8. The default is 6.
func WithDigits(n int) Option { return func(t *TOTP) { t.digits = n } }

// WithPeriod sets the time step. The default is 30 seconds.
func WithPeriod(d time.Duration) Option { return func(t *TOTP) { t.period = d } }

// WithSkew sets how many time steps before and after the current one a code
// may come from. The default is 1; 0 accepts only the current step.
func WithSkew(steps int) Option { return func(t *TOTP) { t.skew = steps } }

// WithClock sets the clock, for deterministic tests.
func WithClock(now func() time.Time) Option {
	return func(t *TOTP) {
		if now != nil {
			t.now = now
		}
	}
}

// TOTP generates and verifies codes with one set of parameters. It is safe
// for concurrent use.
type TOTP struct {
	alg    Algorithm
	digits int
	period time.Duration
	skew   int
	now    func() time.Time
}

// New returns a TOTP with the defaults of RFC 6238 and Google Authenticator:
// SHA1, 6 digits, 30-second steps, and a skew of one step.
func New(opts ...Option) (*TOTP, error) {
	t := &TOTP{alg: SHA1, digits: DefaultDigits, period: DefaultPeriod, skew: DefaultSkew, now: time.Now}
	for _, o := range opts {
		o(t)
	}
	if t.newHash() == nil {
		return nil, fmt.Errorf("totp: unsupported algorithm %q", t.alg)
	}
	if t.digits != 6 && t.digits != 8 {
		return nil, fmt.Errorf("totp: digits must be 6 or 8, not %d", t.digits)
	}
	if t.period < time.Second || t.period%time.Second != 0 {
		return nil, fmt.Errorf("totp: period %v is not a whole number of seconds", t.period)
	}
	if t.skew < 0 || t.skew > 10 {
		return nil, fmt.Errorf("totp: skew %d is outside 0..10", t.skew)
	}
	return t, nil
}

func (t *TOTP) newHash() func() hash.Hash {
	switch t.alg {
	case SHA1:
		return sha1.New
	case SHA256:
		return sha256.New
	case SHA512:
		return sha512.New
	}
	return nil
}

// Step returns the time step that contains at.
func (t *TOTP) Step(at time.Time) int64 {
	return at.Unix() / int64(t.period/time.Second)
}

// Generate returns the code for the time step that contains at.
func (t *TOTP) Generate(secret string, at time.Time) (string, error) {
	key, err := DecodeSecret(secret)
	if err != nil {
		return "", err
	}
	return t.code(key, t.Step(at)), nil
}

func (t *TOTP) code(key []byte, step int64) string {
	m := hmac.New(t.newHash(), key)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1_000_000)
	if t.digits == 8 {
		mod = 100_000_000
	}
	s := strconv.FormatUint(uint64(bin%mod), 10)
	return strings.Repeat("0", t.digits-len(s)) + s
}

// Verify checks code against the current time and returns the time step it
// matched. On its own it does not stop a code from being used twice within
// its window: store the step and reject later codes whose step is not
// greater, or use VerifyOnce.
func (t *TOTP) Verify(secret, code string) (int64, error) {
	return t.VerifyAt(secret, code, t.now())
}

// VerifyAt checks code against the time at and returns the time step it
// matched. Steps are tried from the current one outwards; the comparison is
// constant-time.
func (t *TOTP) VerifyAt(secret, code string, at time.Time) (int64, error) {
	key, err := DecodeSecret(secret)
	if err != nil {
		return 0, err
	}
	code = strings.ReplaceAll(code, " ", "")
	if len(code) != t.digits || strings.Trim(code, "0123456789") != "" {
		return 0, ErrInvalidCode
	}
	now := t.Step(at)
	for _, step := range t.window(now) {
		if subtle.ConstantTimeCompare([]byte(t.code(key, step)), []byte(code)) == 1 {
			return step, nil
		}
	}
	return 0, ErrInvalidCode
}

func (t *TOTP) window(now int64) []int64 {
	steps := []int64{now}
	for i := 1; i <= t.skew; i++ {
		steps = append(steps, now-int64(i), now+int64(i))
	}
	return steps
}

// VerifyOnce verifies code like Verify and then records the matched step in
// store under key (a user ID). A code whose step is not after the last step
// recorded for key fails with ErrReplayed, so each code works once and an
// older code cannot follow a newer one.
func (t *TOTP) VerifyOnce(ctx context.Context, store ReplayStore, key, secret, code string) (int64, error) {
	step, err := t.Verify(secret, code)
	if err != nil {
		return 0, err
	}
	ok, err := store.Use(ctx, key, step)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrReplayed
	}
	return step, nil
}

// URI returns the otpauth://totp/ provisioning URI of the Google
// Authenticator key URI format. issuer may be empty.
func (t *TOTP) URI(issuer, account, secret string) string {
	label := esc(account)
	if issuer != "" {
		label = esc(issuer) + ":" + label
	}
	q := []string{
		"secret=" + esc(strings.ToUpper(strings.TrimRight(secret, "="))),
	}
	if issuer != "" {
		q = append(q, "issuer="+esc(issuer))
	}
	q = append(q,
		"algorithm="+string(t.alg),
		"digits="+strconv.Itoa(t.digits),
		"period="+strconv.Itoa(int(t.period/time.Second)),
	)
	return "otpauth://totp/" + label + "?" + strings.Join(q, "&")
}

// esc percent-encodes s for a URI path segment or query value, with spaces
// as %20: several authenticator apps show a literal + otherwise.
func esc(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}
