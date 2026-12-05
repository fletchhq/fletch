package passkey

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"fmt"
	"math/big"
)

// Algorithm is a COSE algorithm identifier (IANA COSE Algorithms registry).
type Algorithm int64

// The supported signature algorithms.
const (
	ES256 Algorithm = -7
	EdDSA Algorithm = -8
	RS256 Algorithm = -257
)

// DefaultAlgorithms are offered in this order: Ed25519, P-256 ECDSA, then
// RSA for older Windows Hello authenticators.
var DefaultAlgorithms = []Algorithm{EdDSA, ES256, RS256}

const (
	coseKty = 1
	coseAlg = 3
	coseCrv = -1 // also n for RSA
	coseX   = -2 // also e for RSA
	coseY   = -3

	ktyOKP = 1
	ktyEC2 = 2
	ktyRSA = 3

	crvP256    = 1
	crvEd25519 = 6
)

// PublicKey is a parsed COSE_Key.
type PublicKey struct {
	Algorithm Algorithm
	key       crypto.PublicKey
}

// ParsePublicKey parses a COSE_Key as stored in Credential.PublicKey.
func ParsePublicKey(cose []byte) (*PublicKey, error) {
	v, n, err := cborDecode(cose)
	if err != nil || n != len(cose) {
		return nil, fmt.Errorf("%w: public key is not one CBOR item", ErrMalformed)
	}
	return parseCOSEKey(v)
}

func parseCOSEKey(v any) (*PublicKey, error) {
	m, ok := v.(cborMap)
	if !ok {
		return nil, fmt.Errorf("%w: public key is not a map", ErrMalformed)
	}
	kty, _ := m.int(coseKty)
	alg, _ := m.int(coseAlg)
	switch Algorithm(alg) {
	case ES256:
		crv, _ := m.int(coseCrv)
		x, _ := m.bytes(coseX)
		y, _ := m.bytes(coseY)
		if kty != ktyEC2 || crv != crvP256 || len(x) != 32 || len(y) != 32 {
			return nil, fmt.Errorf("%w: bad ES256 key", ErrMalformed)
		}
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
		if err != nil {
			return nil, fmt.Errorf("%w: ES256 point: %v", ErrMalformed, err)
		}
		return &PublicKey{ES256, pub}, nil
	case EdDSA:
		crv, _ := m.int(coseCrv)
		x, _ := m.bytes(coseX)
		if kty != ktyOKP || crv != crvEd25519 || len(x) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("%w: bad Ed25519 key", ErrMalformed)
		}
		return &PublicKey{EdDSA, ed25519.PublicKey(x)}, nil
	case RS256:
		n, _ := m.bytes(coseCrv)
		e, _ := m.bytes(coseX)
		if kty != ktyRSA || len(n) == 0 || len(e) == 0 || len(e) > 4 {
			return nil, fmt.Errorf("%w: bad RS256 key", ErrMalformed)
		}
		var exp int
		for _, b := range e {
			exp = exp<<8 | int(b)
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}
		if pub.N.BitLen() < 2048 || exp < 3 || exp%2 == 0 {
			return nil, fmt.Errorf("%w: weak RS256 key", ErrMalformed)
		}
		return &PublicKey{RS256, pub}, nil
	}
	return nil, fmt.Errorf("%w: %d", ErrUnsupportedAlgorithm, alg)
}

// Verify checks sig over msg.
func (k *PublicKey) Verify(msg, sig []byte) bool {
	switch pub := k.key.(type) {
	case *ecdsa.PublicKey:
		h := sha256.Sum256(msg)
		return ecdsa.VerifyASN1(pub, h[:], sig)
	case ed25519.PublicKey:
		return ed25519.Verify(pub, msg, sig)
	case *rsa.PublicKey:
		h := sha256.Sum256(msg)
		return rsa.VerifyPKCS1v15(pub, crypto.SHA256, h[:], sig) == nil
	}
	return false
}
