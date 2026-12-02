package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// ErrInvalidHash is returned by Verify for a malformed encoded hash.
var ErrInvalidHash = errors.New("auth: invalid password hash")

// PasswordHasher hashes and verifies passwords with argon2id. The encoded
// form is the standard PHC string, so parameters travel with each hash and
// old hashes keep verifying after the defaults change.
type PasswordHasher struct {
	memoryKiB uint32
	time      uint32
	threads   uint8
	keyLen    uint32
	saltLen   uint32
}

// HasherOption configures a PasswordHasher.
type HasherOption func(*PasswordHasher)

// WithArgon2 sets the argon2id cost: memory in KiB, passes, and threads.
func WithArgon2(memoryKiB, passes uint32, threads uint8) HasherOption {
	return func(h *PasswordHasher) {
		if memoryKiB > 0 && passes > 0 && threads > 0 {
			h.memoryKiB, h.time, h.threads = memoryKiB, passes, threads
		}
	}
}

// NewPasswordHasher returns a hasher with the OWASP-recommended argon2id
// defaults (64 MiB, 1 pass, 4 threads) unless overridden.
func NewPasswordHasher(opts ...HasherOption) *PasswordHasher {
	h := &PasswordHasher{memoryKiB: 64 * 1024, time: 1, threads: 4, keyLen: 32, saltLen: 16}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Hash returns the encoded argon2id hash of password with a fresh salt.
func (h *PasswordHasher) Hash(password string) (string, error) {
	salt := make([]byte, h.saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, h.time, h.memoryKiB, h.threads, h.keyLen)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, h.memoryKiB, h.time, h.threads, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// Verify reports whether password matches encoded, comparing in constant time.
func (h *PasswordHasher) Verify(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, ErrInvalidHash
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, ErrInvalidHash
	}
	var m, t uint32
	var p uint8
	params := strings.Split(parts[3], ",")
	if len(params) != 3 {
		return false, ErrInvalidHash
	}
	for _, kv := range params {
		k, v, ok := strings.Cut(kv, "=")
		n, err := strconv.ParseUint(v, 10, 32)
		if !ok || err != nil {
			return false, ErrInvalidHash
		}
		switch k {
		case "m":
			m = uint32(n)
		case "t":
			t = uint32(n)
		case "p":
			if n > 255 {
				return false, ErrInvalidHash
			}
			p = uint8(n)
		default:
			return false, ErrInvalidHash
		}
	}
	if m == 0 || t == 0 || p == 0 || m > 1<<20 || t > 64 {
		return false, ErrInvalidHash
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return false, ErrInvalidHash
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) == 0 {
		return false, ErrInvalidHash
	}
	got := argon2.IDKey([]byte(password), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// Describe reports the provider for AX inspection.
func (h *PasswordHasher) Describe() Description {
	return Description{Provider: "auth.passwordhasher", Settings: map[string]string{
		"hash":       "argon2id",
		"memory_kib": strconv.FormatUint(uint64(h.memoryKiB), 10),
		"passes":     strconv.FormatUint(uint64(h.time), 10),
		"threads":    strconv.FormatUint(uint64(h.threads), 10),
	}}
}
