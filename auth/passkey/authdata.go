package passkey

import (
	"encoding/binary"
	"fmt"
)

// Authenticator data flags (WebAuthn Level 3, 6.1).
const (
	flagUP = 0x01
	flagUV = 0x04
	flagBE = 0x08
	flagBS = 0x10
	flagAT = 0x40
	flagED = 0x80
)

type authData struct {
	rpIDHash  []byte
	flags     byte
	signCount uint32
	aaguid    []byte
	credID    []byte
	pubKey    []byte // COSE_Key bytes
	key       *PublicKey
}

// parseAuthData parses authenticatorData. Attested credential data is
// required when attested is true and forbidden otherwise.
func parseAuthData(b []byte, attested bool) (*authData, error) {
	if len(b) < 37 {
		return nil, fmt.Errorf("%w: authenticator data too short", ErrMalformed)
	}
	a := &authData{rpIDHash: b[:32], flags: b[32], signCount: binary.BigEndian.Uint32(b[33:37])}
	rest := b[37:]
	if a.flags&flagBS != 0 && a.flags&flagBE == 0 {
		return nil, fmt.Errorf("%w: backup state set without backup eligibility", ErrMalformed)
	}
	if (a.flags&flagAT != 0) != attested {
		return nil, fmt.Errorf("%w: attested credential data flag is %v", ErrMalformed, a.flags&flagAT != 0)
	}
	if attested {
		if len(rest) < 18 {
			return nil, fmt.Errorf("%w: attested credential data too short", ErrMalformed)
		}
		a.aaguid = rest[:16]
		n := int(binary.BigEndian.Uint16(rest[16:18]))
		rest = rest[18:]
		if n == 0 || n > 1023 || len(rest) < n {
			return nil, fmt.Errorf("%w: credential ID length %d", ErrMalformed, n)
		}
		a.credID = rest[:n]
		rest = rest[n:]
		v, used, err := cborDecode(rest)
		if err != nil {
			return nil, fmt.Errorf("%w: credential public key", ErrMalformed)
		}
		a.pubKey = rest[:used]
		if a.key, err = parseCOSEKey(v); err != nil {
			return nil, err
		}
		rest = rest[used:]
	}
	if a.flags&flagED != 0 {
		_, used, err := cborDecode(rest)
		if err != nil {
			return nil, fmt.Errorf("%w: extensions", ErrMalformed)
		}
		rest = rest[used:]
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("%w: %d trailing bytes in authenticator data", ErrMalformed, len(rest))
	}
	return a, nil
}
