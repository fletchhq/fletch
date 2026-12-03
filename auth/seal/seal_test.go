package seal_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth/seal"
)

var key = bytes.Repeat([]byte{7}, 32)

type invite struct {
	Org  int    `json:"org"`
	Mail string `json:"mail"`
}

func clocked(t *testing.T, k []byte, now *time.Time, opts ...seal.Option) *seal.Sealer {
	t.Helper()
	s, err := seal.New(k, append(opts, seal.WithClock(func() time.Time { return *now }))...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRoundTripAndExpiry(t *testing.T) {
	now := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	s := clocked(t, key, &now)
	tok, err := s.Seal("invite", invite{7, "a@b.c"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var got invite
	if err := s.Open("invite", tok, &got); err != nil || got != (invite{7, "a@b.c"}) {
		t.Fatalf("%+v %v", got, err)
	}
	now = now.Add(time.Hour)
	if err := s.Open("invite", tok, &got); !errors.Is(err, seal.ErrExpired) {
		t.Fatalf("want ErrExpired, got %v", err)
	}
}

func TestPurposeIsBound(t *testing.T) {
	now := time.Now()
	s := clocked(t, key, &now)
	tok, _ := s.SealBytes("invite", []byte("x"), time.Hour)
	if _, err := s.OpenBytes("unsubscribe", tok); !errors.Is(err, seal.ErrInvalidToken) {
		t.Fatalf("got %v", err)
	}
}

func TestTamperAndGarbage(t *testing.T) {
	now := time.Now()
	s := clocked(t, key, &now)
	tok, _ := s.SealBytes("p", []byte("hello"), time.Hour)
	raw, _ := base64.RawURLEncoding.DecodeString(tok)
	for i := range raw {
		c := bytes.Clone(raw)
		c[i] ^= 1
		if _, err := s.OpenBytes("p", base64.RawURLEncoding.EncodeToString(c)); !errors.Is(err, seal.ErrInvalidToken) {
			t.Fatalf("byte %d: %v", i, err)
		}
	}
	for _, bad := range []string{"", "!!!", "AAAA", tok[:10]} {
		if _, err := s.OpenBytes("p", bad); !errors.Is(err, seal.ErrInvalidToken) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

func TestTokensAreUnique(t *testing.T) {
	now := time.Now()
	s := clocked(t, key, &now)
	a, _ := s.SealBytes("p", []byte("x"), time.Hour)
	b, _ := s.SealBytes("p", []byte("x"), time.Hour)
	if a == b {
		t.Fatal("nonce reused")
	}
}

func TestKeyRotation(t *testing.T) {
	now := time.Now()
	oldKey := bytes.Repeat([]byte{1}, 32)
	tok, _ := clocked(t, oldKey, &now).SealBytes("p", []byte("x"), time.Hour)
	if _, err := clocked(t, key, &now).OpenBytes("p", tok); !errors.Is(err, seal.ErrInvalidToken) {
		t.Fatalf("got %v", err)
	}
	rotated := clocked(t, key, &now, seal.WithPreviousKeys(oldKey))
	if b, err := rotated.OpenBytes("p", tok); err != nil || string(b) != "x" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestBadKeysAndTTL(t *testing.T) {
	if _, err := seal.New([]byte("short")); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := seal.New(key, seal.WithPreviousKeys([]byte("short"))); err == nil {
		t.Fatal("short previous key accepted")
	}
	s, _ := seal.New(key)
	if _, err := s.Seal("p", 1, 0); err == nil {
		t.Fatal("zero ttl accepted")
	}
}

func TestSubSecondTTL(t *testing.T) {
	t0 := time.Date(2020, 1, 1, 0, 0, 0, 250_000_000, time.UTC)
	now := t0
	s := clocked(t, key, &now)
	tok, err := s.SealBytes("p", []byte("x"), 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenBytes("p", tok); err != nil {
		t.Fatalf("at t0: %v", err)
	}
	now = t0.Add(499 * time.Millisecond)
	if _, err := s.OpenBytes("p", tok); err != nil {
		t.Fatalf("at +499ms: %v", err)
	}
	now = t0.Add(500*time.Millisecond + time.Nanosecond)
	if _, err := s.OpenBytes("p", tok); !errors.Is(err, seal.ErrExpired) {
		t.Fatalf("past ttl: %v", err)
	}
}

func TestFractionalTTLKeepsFullDuration(t *testing.T) {
	t0 := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	now := t0
	s := clocked(t, key, &now)
	tok, _ := s.SealBytes("p", []byte("x"), 1500*time.Millisecond)
	now = t0.Add(800 * time.Millisecond)
	if _, err := s.OpenBytes("p", tok); err != nil {
		t.Fatalf("at +800ms: %v", err)
	}
	now = t0.Add(1501 * time.Millisecond)
	if _, err := s.OpenBytes("p", tok); !errors.Is(err, seal.ErrExpired) {
		t.Fatalf("past ttl: %v", err)
	}
}
