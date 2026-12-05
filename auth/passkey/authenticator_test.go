package passkey

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"sync"
	"testing"
)

// kv is one map entry for the test CBOR encoder, which keeps entry order.
type kv struct {
	k, v any
}

type cmap []kv

func cborHead(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n <= 0xff:
		return []byte{major<<5 | 24, byte(n)}
	case n <= 0xffff:
		return binary.BigEndian.AppendUint16([]byte{major<<5 | 25}, uint16(n))
	case n <= 0xffffffff:
		return binary.BigEndian.AppendUint32([]byte{major<<5 | 26}, uint32(n))
	}
	return binary.BigEndian.AppendUint64([]byte{major<<5 | 27}, n)
}

func cborEnc(v any) []byte {
	switch x := v.(type) {
	case int:
		return cborEnc(int64(x))
	case Algorithm:
		return cborEnc(int64(x))
	case int64:
		if x >= 0 {
			return cborHead(0, uint64(x))
		}
		return cborHead(1, uint64(-1-x))
	case string:
		return append(cborHead(3, uint64(len(x))), x...)
	case []byte:
		return append(cborHead(2, uint64(len(x))), x...)
	case []any:
		out := cborHead(4, uint64(len(x)))
		for _, e := range x {
			out = append(out, cborEnc(e)...)
		}
		return out
	case cmap:
		out := cborHead(5, uint64(len(x)))
		for _, e := range x {
			out = append(out, cborEnc(e.k)...)
			out = append(out, cborEnc(e.v)...)
		}
		return out
	case bool:
		if x {
			return []byte{0xf5}
		}
		return []byte{0xf4}
	case nil:
		return []byte{0xf6}
	}
	panic("cborEnc: unsupported type")
}

var (
	rsaOnce sync.Once
	rsaKey  *rsa.PrivateKey
)

// authenticator is a software authenticator holding one credential.
type authenticator struct {
	alg    Algorithm
	priv   crypto.Signer
	credID []byte
	count  uint32
	user   []byte
	aaguid []byte
}

func newAuthenticator(t *testing.T, alg Algorithm) *authenticator {
	t.Helper()
	a := &authenticator{alg: alg, credID: randBytes(t, 32), aaguid: randBytes(t, 16)}
	var err error
	switch alg {
	case ES256:
		a.priv, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case EdDSA:
		_, a.priv, err = ed25519.GenerateKey(rand.Reader)
	case RS256:
		rsaOnce.Do(func() { rsaKey, err = rsa.GenerateKey(rand.Reader, 2048) })
		a.priv = rsaKey
	}
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func (a *authenticator) coseKey() []byte {
	switch k := a.priv.Public().(type) {
	case *ecdsa.PublicKey:
		raw, _ := k.Bytes()
		return cborEnc(cmap{{1, 2}, {3, -7}, {-1, 1}, {-2, raw[1:33]}, {-3, raw[33:]}})
	case ed25519.PublicKey:
		return cborEnc(cmap{{1, 1}, {3, -8}, {-1, 6}, {-2, []byte(k)}})
	case *rsa.PublicKey:
		return cborEnc(cmap{{1, 3}, {3, -257}, {-1, k.N.Bytes()}, {-2, big.NewInt(int64(k.E)).Bytes()}})
	}
	panic("unknown key")
}

func (a *authenticator) sign(t *testing.T, msg []byte) []byte {
	t.Helper()
	var sig []byte
	var err error
	h := sha256.Sum256(msg)
	switch k := a.priv.(type) {
	case *ecdsa.PrivateKey:
		sig, err = ecdsa.SignASN1(rand.Reader, k, h[:])
	case ed25519.PrivateKey:
		sig = ed25519.Sign(k, msg)
	case *rsa.PrivateKey:
		sig, err = rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, h[:])
	}
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

// ceremony describes one response; zero fields take correct values.
type ceremony struct {
	typ         string
	origin      string
	challenge   []byte
	crossOrigin bool
	rpID        string
	flags       *byte
	count       *uint32
	userHandle  []byte
	noHandle    bool
	fmt         string
	attStmt     any
	rawID       []byte
	trailing    []byte
	mutateAuth  func([]byte) []byte
	mutateSig   func([]byte) []byte
}

func flags(f byte) *byte     { return &f }
func count(n uint32) *uint32 { return &n }
func b64(b []byte) string    { return base64.RawURLEncoding.EncodeToString(b) }
func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func (c ceremony) clientData(def string, challenge []byte) []byte {
	ch := challenge
	if c.challenge != nil {
		ch = c.challenge
	}
	b, _ := json.Marshal(map[string]any{
		"type":        or(c.typ, def),
		"challenge":   b64(ch),
		"origin":      or(c.origin, "https://example.com"),
		"crossOrigin": c.crossOrigin,
	})
	return b
}

func (a *authenticator) authData(c ceremony, def byte, attested []byte) []byte {
	h := sha256.Sum256([]byte(or(c.rpID, "example.com")))
	f := def
	if c.flags != nil {
		f = *c.flags
	}
	n := a.count
	if c.count != nil {
		n = *c.count
	}
	out := append(h[:], f)
	out = binary.BigEndian.AppendUint32(out, n)
	out = append(out, attested...)
	return append(out, c.trailing...)
}

func (a *authenticator) register(t *testing.T, opts *CreationOptions, c ceremony) []byte {
	t.Helper()
	a.user = opts.User.ID
	att := append([]byte(nil), a.aaguid...)
	att = binary.BigEndian.AppendUint16(att, uint16(len(a.credID)))
	att = append(att, a.credID...)
	att = append(att, a.coseKey()...)
	auth := a.authData(c, flagUP|flagUV|flagAT, att)
	if c.mutateAuth != nil {
		auth = c.mutateAuth(auth)
	}
	stmt := c.attStmt
	if stmt == nil {
		stmt = cmap{}
	}
	obj := cborEnc(cmap{{"fmt", or(c.fmt, "none")}, {"attStmt", stmt}, {"authData", auth}})
	rawID := a.credID
	if c.rawID != nil {
		rawID = c.rawID
	}
	b, _ := json.Marshal(map[string]any{
		"id":    b64(rawID),
		"rawId": b64(rawID),
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64(c.clientData("webauthn.create", opts.Challenge)),
			"attestationObject": b64(obj),
			"transports":        []string{"internal", "hybrid"},
		},
		"authenticatorAttachment": "platform",
		"clientExtensionResults":  map[string]any{"credProps": map[string]any{"rk": true}},
	})
	return b
}

func (a *authenticator) login(t *testing.T, opts *RequestOptions, c ceremony) []byte {
	t.Helper()
	a.count++
	cd := c.clientData("webauthn.get", opts.Challenge)
	auth := a.authData(c, flagUP|flagUV, nil)
	h := sha256.Sum256(cd)
	sig := a.sign(t, append(append([]byte(nil), auth...), h[:]...))
	if c.mutateSig != nil {
		sig = c.mutateSig(sig)
	}
	if c.mutateAuth != nil {
		auth = c.mutateAuth(auth)
	}
	resp := map[string]any{
		"clientDataJSON":    b64(cd),
		"authenticatorData": b64(auth),
		"signature":         b64(sig),
	}
	handle := a.user
	if c.userHandle != nil {
		handle = c.userHandle
	}
	if !c.noHandle {
		resp["userHandle"] = b64(handle)
	}
	b, _ := json.Marshal(map[string]any{
		"id":       b64(a.credID),
		"rawId":    b64(a.credID),
		"type":     "public-key",
		"response": resp,
	})
	return b
}
