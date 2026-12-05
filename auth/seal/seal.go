// Package seal makes and opens encrypted, expiring tokens for invite,
// unsubscribe, and password-reset links. Tokens are AES-256-GCM sealed, bound
// to a purpose, and URL-safe. It uses only the standard library.
//
//	s, _ := seal.New(key)
//	tok, _ := s.Seal("invite", Invite{Org: 7}, 72*time.Hour)
//	err := s.Open("invite", tok, &inv)
//
// A token sealed for one purpose never opens under another: the purpose is
// authenticated as additional data.
//
// KEMEncryptor and KEMDecryptor make the same kind of token asymmetrically,
// with ML-KEM-768 (FIPS 203): the issuer holds only the encapsulation key.
//
//	dk, _ := mlkem.GenerateKey768()
//	enc, _ := seal.NewKEMEncryptor(dk.EncapsulationKey())
//	tok, _ := enc.Seal("invite", Invite{Org: 7}, 72*time.Hour)
//	dec, _ := seal.NewKEMDecryptor(dk)
//	err := dec.Open("invite", tok, &inv)
package seal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"
)

// KeyLen is the required key length in bytes.
const KeyLen = 32

const (
	version   = 1
	nonceLen  = 12
	headerLen = 1 + nonceLen + 8
)

var (
	// ErrInvalidToken means the token is malformed, was altered, was sealed
	// under another key, or was sealed for another purpose.
	ErrInvalidToken = errors.New("seal: invalid token")
	// ErrExpired means the token is authentic but its time has passed.
	ErrExpired = errors.New("seal: expired")
)

// Option configures a Sealer.
type Option func(*Sealer)

// WithClock sets the clock, for deterministic tests.
func WithClock(now func() time.Time) Option {
	return func(s *Sealer) {
		if now != nil {
			s.now = now
		}
	}
}

// WithPreviousKeys lets Open accept tokens sealed under older keys, for key
// rotation. Seal always uses the current key.
func WithPreviousKeys(keys ...[]byte) Option {
	return func(s *Sealer) {
		for _, k := range keys {
			g, err := newGCM(k)
			if err != nil {
				s.err = err
				return
			}
			s.prev = append(s.prev, g)
		}
	}
}

// Sealer seals and opens tokens. It is safe for concurrent use.
type Sealer struct {
	cur  cipher.AEAD
	prev []cipher.AEAD
	now  func() time.Time
	err  error
}

// New returns a Sealer for key, which must be exactly KeyLen bytes.
func New(key []byte, opts ...Option) (*Sealer, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	s := &Sealer{cur: g, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	if s.err != nil {
		return nil, s.err
	}
	return s, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeyLen {
		return nil, errors.New("seal: key must be 32 bytes")
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// Seal JSON-encodes payload and seals it for purpose, valid for ttl.
func (s *Sealer) Seal(purpose string, payload any, ttl time.Duration) (string, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return s.SealBytes(purpose, b, ttl)
}

// SealBytes seals plaintext for purpose, valid for ttl. The token carries a
// version byte, a random nonce, and the expiry, all authenticated.
func (s *Sealer) SealBytes(purpose string, plaintext []byte, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", errors.New("seal: ttl must be positive")
	}
	buf := make([]byte, headerLen, headerLen+len(plaintext)+s.cur.Overhead())
	buf[0] = version
	if _, err := rand.Read(buf[1 : 1+nonceLen]); err != nil {
		return "", err
	}
	binary.BigEndian.PutUint64(buf[1+nonceLen:], uint64(s.now().Add(ttl).UnixNano()))
	buf = s.cur.Seal(buf, buf[1:1+nonceLen], plaintext, aad(buf[0], buf[1+nonceLen:headerLen], purpose))
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Open verifies token for purpose and JSON-decodes its payload into dst.
func (s *Sealer) Open(purpose, token string, dst any) error {
	b, err := s.OpenBytes(purpose, token)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return ErrInvalidToken
	}
	return nil
}

// OpenBytes verifies token for purpose and returns its payload. It returns
// ErrInvalidToken for any token that does not authenticate, and ErrExpired
// only for an authentic token past its expiry.
func (s *Sealer) OpenBytes(purpose, token string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) < headerLen || raw[0] != version {
		return nil, ErrInvalidToken
	}
	nonce := raw[1 : 1+nonceLen]
	exp := raw[1+nonceLen : headerLen]
	ad := aad(raw[0], exp, purpose)
	var pt []byte
	ok := false
	for _, g := range append([]cipher.AEAD{s.cur}, s.prev...) {
		if pt, err = g.Open(nil, nonce, raw[headerLen:], ad); err == nil {
			ok = true
			break
		}
	}
	if !ok {
		return nil, ErrInvalidToken
	}
	if s.now().UnixNano() >= int64(binary.BigEndian.Uint64(exp)) {
		return nil, ErrExpired
	}
	return pt, nil
}

func aad(v byte, exp []byte, purpose string) []byte {
	out := make([]byte, 0, 1+len(exp)+len(purpose))
	out = append(out, v)
	out = append(out, exp...)
	return append(out, purpose...)
}
