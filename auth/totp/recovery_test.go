package totp

import (
	"errors"
	"regexp"
	"strings"
	"testing"
)

var recoveryShape = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{4}(-[0-9A-HJKMNP-TV-Z]{4}){3}$`)

func TestGenerateRecoveryCodes(t *testing.T) {
	codes, err := GenerateRecoveryCodes(DefaultRecoveryCodes)
	if err != nil || len(codes) != 10 {
		t.Fatalf("%d %v", len(codes), err)
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if !recoveryShape.MatchString(c) || seen[c] {
			t.Fatalf("bad or repeated code %q", c)
		}
		seen[c] = true
	}
	for _, n := range []int{0, -1, 101} {
		if _, err := GenerateRecoveryCodes(n); err == nil {
			t.Errorf("count %d accepted", n)
		}
	}
}

func TestNormalizeRecoveryCode(t *testing.T) {
	for in, want := range map[string]string{
		"ABCD-EFGH-JKMN-PQRS":   "ABCDEFGHJKMNPQRS",
		"abcd efgh jkmn pqrs":   "ABCDEFGHJKMNPQRS",
		"O0IL-oil1-0000-1111":   "0011011100001111",
		" abcdefghjkmnpqrs ":    "ABCDEFGHJKMNPQRS",
		"ABCD-EFGH-JKMN-PQRSTV": "",
		"ABCD-EFGH-JKMN-PQRU":   "",
		"ABCD-EFGH-JKMN-PQR":    "",
		"ABCD-EFGH-JKMN-PQRÉ":   "",
	} {
		got, ok := NormalizeRecoveryCode(in)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v, want %q", in, got, ok, want)
		}
	}
}

func TestVerifyRecoveryCode(t *testing.T) {
	codes, _ := GenerateRecoveryCodes(5)
	hashes := make([]string, len(codes))
	for i, c := range codes {
		h, err := HashRecoveryCode(c)
		if err != nil || len(h) != 64 || strings.Contains(h, c) {
			t.Fatalf("%q %v", h, err)
		}
		hashes[i] = h
	}
	i, err := VerifyRecoveryCode(strings.ToLower(strings.ReplaceAll(codes[3], "-", " ")), hashes)
	if err != nil || i != 3 {
		t.Fatalf("got %d %v", i, err)
	}

	hashes = append(hashes[:i], hashes[i+1:]...)
	if _, err := VerifyRecoveryCode(codes[3], hashes); !errors.Is(err, ErrInvalidRecoveryCode) {
		t.Fatalf("used code accepted: %v", err)
	}

	tampered := []byte(codes[0])
	if tampered[0] == '0' {
		tampered[0] = '1'
	} else {
		tampered[0] = '0'
	}
	if _, err := VerifyRecoveryCode(string(tampered), hashes); !errors.Is(err, ErrInvalidRecoveryCode) {
		t.Fatalf("tampered code accepted: %v", err)
	}
	if _, err := VerifyRecoveryCode("nope", hashes); !errors.Is(err, ErrInvalidRecoveryCode) {
		t.Fatalf("malformed code accepted: %v", err)
	}
	bad := append([]string(nil), hashes...)
	bad[0] = bad[0][:63] + "x"
	if _, err := VerifyRecoveryCode(codes[0], bad); !errors.Is(err, ErrInvalidRecoveryCode) {
		t.Fatalf("tampered hash accepted: %v", err)
	}
	if _, err := VerifyRecoveryCode(codes[0], nil); !errors.Is(err, ErrInvalidRecoveryCode) {
		t.Fatalf("no hashes: %v", err)
	}
}
