package seal_test

import (
	"bytes"
	"crypto/mlkem"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth/seal"
)

const kemHeaderLen = 1 + mlkem.CiphertextSize768 + 12 + 8

func newDK(t *testing.T) *mlkem.DecapsulationKey768 {
	t.Helper()
	dk, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	return dk
}

func kemPair(t *testing.T, dk *mlkem.DecapsulationKey768, now *time.Time, opts ...seal.KEMOption) (*seal.KEMEncryptor, *seal.KEMDecryptor) {
	t.Helper()
	clock := seal.WithKEMClock(func() time.Time { return *now })
	enc, err := seal.NewKEMEncryptor(dk.EncapsulationKey(), clock)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := seal.NewKEMDecryptor(dk, append(opts, clock)...)
	if err != nil {
		t.Fatal(err)
	}
	return enc, dec
}

func TestKEMRoundTripAndExpiry(t *testing.T) {
	now := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	enc, dec := kemPair(t, newDK(t), &now)
	tok, err := enc.Seal("invite", invite{7, "a@b.c"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var got invite
	if err := dec.Open("invite", tok, &got); err != nil || got != (invite{7, "a@b.c"}) {
		t.Fatalf("%+v %v", got, err)
	}
	now = now.Add(time.Hour)
	if err := dec.Open("invite", tok, &got); !errors.Is(err, seal.ErrExpired) {
		t.Fatalf("want ErrExpired, got %v", err)
	}
}

func TestKEMPurposeIsBound(t *testing.T) {
	now := time.Now()
	enc, dec := kemPair(t, newDK(t), &now)
	tok, _ := enc.SealBytes("invite", []byte("x"), time.Hour)
	if _, err := dec.OpenBytes("unsubscribe", tok); !errors.Is(err, seal.ErrInvalidToken) {
		t.Fatalf("got %v", err)
	}
}

func TestKEMTamperAndGarbage(t *testing.T) {
	now := time.Now()
	enc, dec := kemPair(t, newDK(t), &now)
	tok, _ := enc.SealBytes("p", []byte("hello"), time.Hour)
	raw, _ := base64.RawURLEncoding.DecodeString(tok)
	if b, err := dec.OpenBytes("p", tok); err != nil || string(b) != "hello" {
		t.Fatalf("%q %v", b, err)
	}
	regions := map[string][]int{
		"version":        {0},
		"KEM ciphertext": {1, 500, mlkem.CiphertextSize768},
		"nonce":          {1 + mlkem.CiphertextSize768},
		"expiry":         {kemHeaderLen - 1},
		"AES ciphertext": {kemHeaderLen, len(raw) - 1},
	}
	for name, idx := range regions {
		for _, i := range idx {
			c := bytes.Clone(raw)
			c[i] ^= 1
			if _, err := dec.OpenBytes("p", base64.RawURLEncoding.EncodeToString(c)); !errors.Is(err, seal.ErrInvalidToken) {
				t.Fatalf("%s byte %d: %v", name, i, err)
			}
		}
	}
	unknown := bytes.Clone(raw)
	unknown[0] = 9
	for name, bad := range map[string]string{
		"empty":            "",
		"not base64":       "!!!",
		"short":            "AAAA",
		"truncated header": tok[:200],
		"no tag":           base64.RawURLEncoding.EncodeToString(raw[:kemHeaderLen]),
		"truncated tag":    base64.RawURLEncoding.EncodeToString(raw[:len(raw)-1]),
		"unknown version":  base64.RawURLEncoding.EncodeToString(unknown),
	} {
		if _, err := dec.OpenBytes("p", bad); !errors.Is(err, seal.ErrInvalidToken) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestKEMAndSymmetricTokensDoNotCross(t *testing.T) {
	now := time.Now()
	enc, dec := kemPair(t, newDK(t), &now)
	s := clocked(t, key, &now)
	sym, _ := s.SealBytes("p", []byte("x"), time.Hour)
	if _, err := dec.OpenBytes("p", sym); !errors.Is(err, seal.ErrInvalidToken) {
		t.Fatalf("KEM decryptor opened a Sealer token: %v", err)
	}
	kem, _ := enc.SealBytes("p", []byte("x"), time.Hour)
	if _, err := s.OpenBytes("p", kem); !errors.Is(err, seal.ErrInvalidToken) {
		t.Fatalf("Sealer opened a KEM token: %v", err)
	}
}

func TestKEMTokensAreUnique(t *testing.T) {
	now := time.Now()
	enc, _ := kemPair(t, newDK(t), &now)
	a, _ := enc.SealBytes("p", []byte("x"), time.Hour)
	b, _ := enc.SealBytes("p", []byte("x"), time.Hour)
	if a == b {
		t.Fatal("two tokens are identical")
	}
}

func TestKEMKeyRotation(t *testing.T) {
	now := time.Now()
	oldDK, curDK := newDK(t), newDK(t)
	oldEnc, _ := kemPair(t, oldDK, &now)
	tok, _ := oldEnc.SealBytes("p", []byte("x"), time.Hour)

	_, plain := kemPair(t, curDK, &now)
	if _, err := plain.OpenBytes("p", tok); !errors.Is(err, seal.ErrInvalidToken) {
		t.Fatalf("got %v", err)
	}
	curEnc, rotated := kemPair(t, curDK, &now, seal.WithPreviousDecapsulationKeys(oldDK))
	if b, err := rotated.OpenBytes("p", tok); err != nil || string(b) != "x" {
		t.Fatalf("old token: %q %v", b, err)
	}
	fresh, _ := curEnc.SealBytes("p", []byte("y"), time.Hour)
	if b, err := rotated.OpenBytes("p", fresh); err != nil || string(b) != "y" {
		t.Fatalf("new token: %q %v", b, err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := rotated.OpenBytes("p", tok); !errors.Is(err, seal.ErrExpired) {
		t.Fatalf("expired old-key token: %v", err)
	}
}

func TestKEMBadKeysOptionsAndTTL(t *testing.T) {
	dk := newDK(t)
	if _, err := seal.NewKEMEncryptor(nil); err == nil {
		t.Fatal("nil encapsulation key accepted")
	}
	if _, err := seal.NewKEMDecryptor(nil); err == nil {
		t.Fatal("nil decapsulation key accepted")
	}
	if _, err := seal.NewKEMDecryptor(dk, seal.WithPreviousDecapsulationKeys(nil)); err == nil {
		t.Fatal("nil previous key accepted")
	}
	if _, err := seal.NewKEMEncryptor(dk.EncapsulationKey(), seal.WithPreviousDecapsulationKeys(newDK(t))); err == nil {
		t.Fatal("previous decapsulation keys accepted on an encryptor")
	}
	enc, _ := seal.NewKEMEncryptor(dk.EncapsulationKey())
	for _, ttl := range []time.Duration{0, -time.Second} {
		if _, err := enc.SealBytes("p", []byte("x"), ttl); err == nil {
			t.Fatalf("ttl %v accepted", ttl)
		}
	}
	dec, _ := seal.NewKEMDecryptor(dk)
	tok, _ := enc.Seal("p", "not an invite", time.Hour)
	var inv invite
	if err := dec.Open("p", tok, &inv); !errors.Is(err, seal.ErrInvalidToken) {
		t.Fatalf("payload of the wrong shape: %v", err)
	}
}
