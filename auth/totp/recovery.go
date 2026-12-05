package totp

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// DefaultRecoveryCodes is how many recovery codes to issue at once.
const DefaultRecoveryCodes = 10

// ErrInvalidRecoveryCode means the recovery code is malformed or matches no
// stored hash.
var ErrInvalidRecoveryCode = errors.New("totp: invalid recovery code")

// crockford is Crockford's base32 alphabet: no I, L, O, or U.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

const recoveryLen = 16

// GenerateRecoveryCodes returns n random single-use recovery codes of 80
// bits each, formatted XXXX-XXXX-XXXX-XXXX in Crockford base32. Show them to
// the user once and store only their HashRecoveryCode hashes.
func GenerateRecoveryCodes(n int) ([]string, error) {
	if n < 1 || n > 100 {
		return nil, fmt.Errorf("totp: recovery code count %d is outside 1..100", n)
	}
	codes := make([]string, n)
	buf := make([]byte, recoveryLen)
	for i := range codes {
		if _, err := rand.Read(buf); err != nil {
			return nil, err
		}
		var b strings.Builder
		for j, c := range buf {
			if j > 0 && j%4 == 0 {
				b.WriteByte('-')
			}
			b.WriteByte(crockford[c&31])
		}
		codes[i] = b.String()
	}
	return codes, nil
}

// NormalizeRecoveryCode upper-cases code, drops dashes and spaces, and maps
// the look-alikes O to 0 and I and L to 1. It reports false when the result
// is not a well-formed recovery code.
func NormalizeRecoveryCode(code string) (string, bool) {
	var b strings.Builder
	for _, r := range strings.ToUpper(code) {
		switch r {
		case '-', ' ':
			continue
		case 'O':
			r = '0'
		case 'I', 'L':
			r = '1'
		}
		if r > 127 || !strings.ContainsRune(crockford, r) {
			return "", false
		}
		b.WriteRune(r)
	}
	if b.Len() != recoveryLen {
		return "", false
	}
	return b.String(), true
}

// HashRecoveryCode returns the hex SHA-256 of the normalized code, the value
// to store. An unsalted fast hash is safe here because each code carries 80
// random bits.
func HashRecoveryCode(code string) (string, error) {
	n, ok := NormalizeRecoveryCode(code)
	if !ok {
		return "", ErrInvalidRecoveryCode
	}
	sum := sha256.Sum256([]byte(n))
	return hex.EncodeToString(sum[:]), nil
}

// VerifyRecoveryCode reports which of hashes matches code. It compares
// against every hash in constant time. On success, delete hashes[i] so the
// code cannot be used again.
func VerifyRecoveryCode(code string, hashes []string) (int, error) {
	h, err := HashRecoveryCode(code)
	if err != nil {
		return -1, err
	}
	found := -1
	for i, want := range hashes {
		if subtle.ConstantTimeCompare([]byte(h), []byte(want)) == 1 && found < 0 {
			found = i
		}
	}
	if found < 0 {
		return -1, ErrInvalidRecoveryCode
	}
	return found, nil
}
