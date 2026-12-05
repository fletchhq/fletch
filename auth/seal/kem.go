package seal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"
)

const (
	kemVersion   = 2
	kemCTLen     = mlkem.CiphertextSize768
	kemHeaderLen = 1 + kemCTLen + nonceLen + 8
	kemInfo      = "fletch/auth/seal ML-KEM-768 AES-256-GCM v2\x00"
)

// KEMOption configures a KEMEncryptor or KEMDecryptor.
type KEMOption func(*kemConfig)

type kemConfig struct {
	now  func() time.Time
	prev []*mlkem.DecapsulationKey768
	err  error
}

// WithKEMClock sets the clock, for deterministic tests.
func WithKEMClock(now func() time.Time) KEMOption {
	return func(c *kemConfig) {
		if now != nil {
			c.now = now
		}
	}
}

// WithPreviousDecapsulationKeys lets a KEMDecryptor open tokens sealed to
// older keys, for key rotation: publish the new encapsulation key, keep the
// old decapsulation keys here until their tokens expire. It is an error on a
// KEMEncryptor.
func WithPreviousDecapsulationKeys(prev ...*mlkem.DecapsulationKey768) KEMOption {
	return func(c *kemConfig) {
		for _, dk := range prev {
			if dk == nil {
				c.err = errors.New("seal: nil previous decapsulation key")
				return
			}
		}
		c.prev = append(c.prev, prev...)
	}
}

func newKEMConfig(opts []KEMOption) (kemConfig, error) {
	c := kemConfig{now: time.Now}
	for _, o := range opts {
		o(&c)
	}
	return c, c.err
}

// KEMEncryptor seals tokens to an ML-KEM-768 encapsulation key, so a service
// that only holds the public key can issue tokens that only the holder of the
// decapsulation key can open. Each token encapsulates a fresh shared secret,
// derives an AES-256-GCM key from it with HKDF-SHA256, and carries the same
// purpose binding and expiry as a Sealer token. It is safe for concurrent use.
type KEMEncryptor struct {
	ek  *mlkem.EncapsulationKey768
	now func() time.Time
}

// NewKEMEncryptor returns a KEMEncryptor for ek.
func NewKEMEncryptor(ek *mlkem.EncapsulationKey768, opts ...KEMOption) (*KEMEncryptor, error) {
	if ek == nil {
		return nil, errors.New("seal: nil encapsulation key")
	}
	c, err := newKEMConfig(opts)
	if err != nil {
		return nil, err
	}
	if len(c.prev) > 0 {
		return nil, errors.New("seal: previous decapsulation keys apply only to a KEMDecryptor")
	}
	return &KEMEncryptor{ek: ek, now: c.now}, nil
}

// Seal JSON-encodes payload and seals it for purpose, valid for ttl.
func (e *KEMEncryptor) Seal(purpose string, payload any, ttl time.Duration) (string, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return e.SealBytes(purpose, b, ttl)
}

// SealBytes seals plaintext for purpose, valid for ttl. The token carries a
// version byte, the ML-KEM ciphertext, a random nonce, and the expiry, all
// authenticated.
func (e *KEMEncryptor) SealBytes(purpose string, plaintext []byte, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", errors.New("seal: ttl must be positive")
	}
	shared, ct := e.ek.Encapsulate()
	g, err := kemGCM(shared, ct, purpose)
	if err != nil {
		return "", err
	}
	buf := make([]byte, kemHeaderLen, kemHeaderLen+len(plaintext)+g.Overhead())
	buf[0] = kemVersion
	copy(buf[1:], ct)
	nonce := buf[1+kemCTLen : 1+kemCTLen+nonceLen]
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	exp := buf[1+kemCTLen+nonceLen : kemHeaderLen]
	binary.BigEndian.PutUint64(exp, uint64(e.now().Add(ttl).UnixNano()))
	buf = g.Seal(buf, nonce, plaintext, aad(kemVersion, exp, purpose))
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// KEMDecryptor opens tokens made by a KEMEncryptor. It is safe for
// concurrent use.
type KEMDecryptor struct {
	keys []*mlkem.DecapsulationKey768
	now  func() time.Time
}

// NewKEMDecryptor returns a KEMDecryptor for dk. Its encapsulation key,
// dk.EncapsulationKey(), is what a KEMEncryptor seals to.
func NewKEMDecryptor(dk *mlkem.DecapsulationKey768, opts ...KEMOption) (*KEMDecryptor, error) {
	if dk == nil {
		return nil, errors.New("seal: nil decapsulation key")
	}
	c, err := newKEMConfig(opts)
	if err != nil {
		return nil, err
	}
	return &KEMDecryptor{keys: append([]*mlkem.DecapsulationKey768{dk}, c.prev...), now: c.now}, nil
}

// Open verifies token for purpose and JSON-decodes its payload into dst.
func (d *KEMDecryptor) Open(purpose, token string, dst any) error {
	b, err := d.OpenBytes(purpose, token)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return ErrInvalidToken
	}
	return nil
}

// OpenBytes verifies token for purpose and returns its payload. It returns
// ErrInvalidToken for any token that does not authenticate, including a
// Sealer token, and ErrExpired only for an authentic token past its expiry.
func (d *KEMDecryptor) OpenBytes(purpose, token string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) < kemHeaderLen || raw[0] != kemVersion {
		return nil, ErrInvalidToken
	}
	ct := raw[1 : 1+kemCTLen]
	nonce := raw[1+kemCTLen : 1+kemCTLen+nonceLen]
	exp := raw[1+kemCTLen+nonceLen : kemHeaderLen]
	ad := aad(raw[0], exp, purpose)
	var pt []byte
	ok := false
	for _, dk := range d.keys {
		shared, err := dk.Decapsulate(ct)
		if err != nil {
			return nil, ErrInvalidToken
		}
		g, err := kemGCM(shared, ct, purpose)
		if err != nil {
			return nil, ErrInvalidToken
		}
		if pt, err = g.Open(nil, nonce, raw[kemHeaderLen:], ad); err == nil {
			ok = true
			break
		}
	}
	if !ok {
		return nil, ErrInvalidToken
	}
	if d.now().UnixNano() >= int64(binary.BigEndian.Uint64(exp)) {
		return nil, ErrExpired
	}
	return pt, nil
}

func kemGCM(shared, ct []byte, purpose string) (cipher.AEAD, error) {
	info := make([]byte, 0, len(kemInfo)+len(ct)+len(purpose))
	info = append(info, kemInfo...)
	info = append(info, ct...)
	info = append(info, purpose...)
	key, err := hkdf.Key(sha256.New, shared, nil, string(info), KeyLen)
	if err != nil {
		return nil, err
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}
