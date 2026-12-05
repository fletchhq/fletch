package totp

import (
	"context"
	"encoding/base32"
	"errors"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func secretOf(s string) string { return base32.StdEncoding.EncodeToString([]byte(s)) }

func TestRFC6238Vectors(t *testing.T) {
	seeds := map[Algorithm]string{
		SHA1:   secretOf("12345678901234567890"),
		SHA256: secretOf("12345678901234567890123456789012"),
		SHA512: secretOf("1234567890123456789012345678901234567890123456789012345678901234"),
	}
	vectors := []struct {
		unix  int64
		codes map[Algorithm]string
	}{
		{59, map[Algorithm]string{SHA1: "94287082", SHA256: "46119246", SHA512: "90693936"}},
		{1111111109, map[Algorithm]string{SHA1: "07081804", SHA256: "68084774", SHA512: "25091201"}},
		{1111111111, map[Algorithm]string{SHA1: "14050471", SHA256: "67062674", SHA512: "99943326"}},
		{1234567890, map[Algorithm]string{SHA1: "89005924", SHA256: "91819424", SHA512: "93441116"}},
		{2000000000, map[Algorithm]string{SHA1: "69279037", SHA256: "90698825", SHA512: "38618901"}},
		{20000000000, map[Algorithm]string{SHA1: "65353130", SHA256: "77737706", SHA512: "47863826"}},
	}
	for _, v := range vectors {
		at := time.Unix(v.unix, 0)
		for alg, want := range v.codes {
			tp, err := New(WithAlgorithm(alg), WithDigits(8), WithSkew(0))
			if err != nil {
				t.Fatal(err)
			}
			got, err := tp.Generate(seeds[alg], at)
			if err != nil || got != want {
				t.Errorf("%s at %d: %q %v, want %s", alg, v.unix, got, err, want)
			}
			step, err := tp.VerifyAt(seeds[alg], want, at)
			if err != nil || step != v.unix/30 {
				t.Errorf("%s at %d: verify step %d %v", alg, v.unix, step, err)
			}
		}
	}
	six, _ := New()
	if got, _ := six.Generate(seeds[SHA1], time.Unix(59, 0)); got != "287082" {
		t.Errorf("6-digit SHA1 at 59: %s", got)
	}
}

func TestSkewBoundaries(t *testing.T) {
	secret, _ := GenerateSecret()
	base := time.Unix(1_700_000_010, 0)
	for _, c := range []struct {
		skew   int
		offset time.Duration
		ok     bool
	}{
		{1, 0, true},
		{1, -30 * time.Second, true},
		{1, 30 * time.Second, true},
		{1, -60 * time.Second, false},
		{1, 60 * time.Second, false},
		{0, -30 * time.Second, false},
		{0, 0, true},
		{2, 60 * time.Second, true},
		{2, -60 * time.Second, true},
		{2, 90 * time.Second, false},
	} {
		tp, _ := New(WithSkew(c.skew))
		code, _ := tp.Generate(secret, base.Add(c.offset))
		step, err := tp.VerifyAt(secret, code, base)
		if c.ok != (err == nil) {
			t.Errorf("skew %d offset %v: err %v", c.skew, c.offset, err)
		}
		if err == nil && step != tp.Step(base.Add(c.offset)) {
			t.Errorf("skew %d offset %v: step %d", c.skew, c.offset, step)
		}
	}
	tp, _ := New()
	start := time.Unix(1_700_000_010, 0)
	code, _ := tp.Generate(secret, start)
	if _, err := tp.VerifyAt(secret, code, start.Add(59*time.Second)); err != nil {
		t.Errorf("last second of the next step rejected: %v", err)
	}
	if _, err := tp.VerifyAt(secret, code, start.Add(60*time.Second)); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("two steps later accepted: %v", err)
	}
}

func TestRejectsWrongInputs(t *testing.T) {
	secret, _ := GenerateSecret()
	other, _ := GenerateSecret()
	at := time.Unix(1_700_000_000, 0)
	tp, _ := New()
	code, _ := tp.Generate(secret, at)
	sha256, _ := New(WithAlgorithm(SHA256))
	eight, _ := New(WithDigits(8))
	code8, _ := eight.Generate(secret, at)
	cases := map[string]func() error{
		"other secret": func() error { _, err := tp.VerifyAt(other, code, at); return err },
		"other alg":    func() error { _, err := sha256.VerifyAt(secret, code, at); return err },
		"8 digits as 6": func() error {
			_, err := tp.VerifyAt(secret, code8, at)
			return err
		},
		"6 digits as 8": func() error { _, err := eight.VerifyAt(secret, code, at); return err },
		"letters":       func() error { _, err := tp.VerifyAt(secret, "12a456", at); return err },
		"short":         func() error { _, err := tp.VerifyAt(secret, code[:5], at); return err },
		"empty":         func() error { _, err := tp.VerifyAt(secret, "", at); return err },
		"plus sign":     func() error { _, err := tp.VerifyAt(secret, "+12345", at); return err },
	}
	for name, f := range cases {
		if err := f(); !errors.Is(err, ErrInvalidCode) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := tp.VerifyAt(secret, code[:3]+" "+code[3:], at); err != nil {
		t.Errorf("spaced code rejected: %v", err)
	}
	if _, err := tp.VerifyAt(strings.ToLower(secret), code, at); err != nil {
		t.Errorf("lower-case secret rejected: %v", err)
	}
	if _, err := tp.VerifyAt("not base32!", code, at); !errors.Is(err, ErrInvalidSecret) {
		t.Errorf("bad secret: %v", err)
	}
	if _, err := tp.VerifyAt(secretOf("short"), code, at); !errors.Is(err, ErrInvalidSecret) {
		t.Errorf("short secret: %v", err)
	}
}

func TestNewValidates(t *testing.T) {
	for name, o := range map[string]Option{
		"alg":    WithAlgorithm("MD5"),
		"digits": WithDigits(7),
		"period": WithPeriod(1500 * time.Millisecond),
		"skew":   WithSkew(-1),
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestGenerateSecret(t *testing.T) {
	s, err := GenerateSecret()
	if err != nil || len(s) != 32 || strings.ContainsAny(s, "=") {
		t.Fatalf("%q %v", s, err)
	}
	key, err := DecodeSecret(s)
	if err != nil || len(key) != 20 {
		t.Fatalf("%d %v", len(key), err)
	}
	if t2, _ := GenerateSecret(); t2 == s {
		t.Fatal("secrets repeat")
	}
	if _, err := GenerateSecretSize(10); err == nil {
		t.Fatal("10-byte secret accepted")
	}
}

func TestVerifyOnceRejectsReplay(t *testing.T) {
	ctx := context.Background()
	secret, _ := GenerateSecret()
	now := time.Unix(1_700_000_000, 0)
	tp, _ := New(WithClock(func() time.Time { return now }))
	store := NewMemoryReplayStore()
	code, _ := tp.Generate(secret, now)

	step, err := tp.VerifyOnce(ctx, store, "u1", secret, code)
	if err != nil || step != tp.Step(now) {
		t.Fatalf("first use: %d %v", step, err)
	}
	if _, err := tp.VerifyOnce(ctx, store, "u1", secret, code); !errors.Is(err, ErrReplayed) {
		t.Fatalf("second use: %v", err)
	}
	if _, err := tp.VerifyOnce(ctx, store, "u2", secret, code); err != nil {
		t.Fatalf("other user: %v", err)
	}
	older, _ := tp.Generate(secret, now.Add(-30*time.Second))
	if _, err := tp.VerifyOnce(ctx, store, "u1", secret, older); !errors.Is(err, ErrReplayed) {
		t.Fatalf("older step after newer: %v", err)
	}
	now = now.Add(30 * time.Second)
	next, _ := tp.Generate(secret, now)
	if _, err := tp.VerifyOnce(ctx, store, "u1", secret, next); err != nil {
		t.Fatalf("next step: %v", err)
	}
	wrong := next[:5] + string('0'+(next[5]-'0'+1)%10)
	if _, err := tp.VerifyOnce(ctx, store, "u3", secret, wrong); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("wrong code: %v", err)
	}
	if ok, _ := store.Use(ctx, "u3", 1); !ok {
		t.Fatal("a failed code recorded a step")
	}
}

func TestMemoryReplayStoreIsAtomic(t *testing.T) {
	store := NewMemoryReplayStore()
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			if ok, _ := store.Use(context.Background(), "k", 42); ok {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d concurrent uses of one step succeeded", wins.Load())
	}
}

func TestURI(t *testing.T) {
	tp, _ := New(WithAlgorithm(SHA256), WithDigits(8), WithPeriod(60*time.Second))
	got := tp.URI("Acme & Co", "ada+1@example.com", "JBSWY3DPEHPK3PXP")
	want := "otpauth://totp/Acme%20%26%20Co:ada%2B1%40example.com?secret=JBSWY3DPEHPK3PXP&issuer=Acme%20%26%20Co&algorithm=SHA256&digits=8&period=60"
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme != "otpauth" || u.Host != "totp" || u.Path != "/Acme & Co:ada+1@example.com" ||
		q.Get("issuer") != "Acme & Co" || q.Get("secret") != "JBSWY3DPEHPK3PXP" || q.Get("period") != "60" {
		t.Fatalf("round trip: %+v %v", u, q)
	}
	def, _ := New()
	if got := def.URI("", "a:b", "jbswy3dpehpk3pxp===="); got != "otpauth://totp/a%3Ab?secret=JBSWY3DPEHPK3PXP&algorithm=SHA1&digits=6&period=30" {
		t.Fatalf("no issuer: %s", got)
	}
}

func TestQRCodeSVG(t *testing.T) {
	tp, _ := New()
	secret, _ := GenerateSecret()
	svg, err := QRCodeSVG(tp.URI("Acme", "ada@example.com", secret))
	if err != nil || !strings.HasPrefix(svg, "<svg ") || !strings.HasSuffix(svg, "</svg>") ||
		!strings.Contains(svg, `aria-label="Scan with your authenticator app"`) {
		t.Fatalf("%v %s", err, svg)
	}
	if _, err := QRCodeSVG(strings.Repeat("x", 3000)); err == nil {
		t.Fatal("oversized URI accepted")
	}
}
