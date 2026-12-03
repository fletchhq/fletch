package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func signedReq(v *HMACVerifier, secret, body string, ts time.Time) *http.Request {
	r := httptest.NewRequest("POST", "/hooks", strings.NewReader(body))
	tss := strconv.FormatInt(ts.Unix(), 10)
	r.Header.Set(v.SignatureHeader, v.Sign([]byte(secret), tss, []byte(body)))
	if v.TimestampHeader != "" {
		r.Header.Set(v.TimestampHeader, tss)
	}
	return r
}

func TestHMACVerifierPlain(t *testing.T) {
	v := NewHMACVerifier("s3cret", "X-Sig")
	v.Prefix = "sha256="
	body := `{"id":"evt_1"}`
	if err := v.Verify(signedReq(v, "s3cret", body, t0), []byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := v.Verify(signedReq(v, "other", body, t0), []byte(body)); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("wrong secret: %v", err)
	}
	if err := v.Verify(signedReq(v, "s3cret", body, t0), []byte(body+" ")); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered body: %v", err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	if err := v.Verify(r, nil); !errors.Is(err, ErrMissingSignature) {
		t.Fatalf("missing: %v", err)
	}
	r.Header.Set("X-Sig", "sha256=zz-not-hex")
	if err := v.Verify(r, nil); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestHMACVerifierTimestampAndRotation(t *testing.T) {
	v := &HMACVerifier{Secrets: [][]byte{[]byte("new"), []byte("old")}, SignatureHeader: "X-Sig", TimestampHeader: "X-Ts", Tolerance: time.Minute, Encoding: Base64,
		Now: func() time.Time { return t0 }}
	body := "payload"
	for _, secret := range []string{"new", "old"} {
		if err := v.Verify(signedReq(v, secret, body, t0.Add(-30*time.Second)), []byte(body)); err != nil {
			t.Fatalf("%s: %v", secret, err)
		}
	}
	for _, ts := range []time.Time{t0.Add(-2 * time.Minute), t0.Add(2 * time.Minute)} {
		if err := v.Verify(signedReq(v, "new", body, ts), []byte(body)); !errors.Is(err, ErrStaleTimestamp) {
			t.Fatalf("%v: %v", ts, err)
		}
	}
	r := signedReq(v, "new", body, t0)
	r.Header.Del("X-Ts")
	if err := v.Verify(r, []byte(body)); !errors.Is(err, ErrMissingSignature) {
		t.Fatalf("missing ts: %v", err)
	}
	r = signedReq(v, "new", body, t0)
	r.Header.Set("X-Ts", "abc")
	if err := v.Verify(r, []byte(body)); !errors.Is(err, ErrStaleTimestamp) {
		t.Fatalf("bad ts: %v", err)
	}
	r = signedReq(v, "new", body, t0)
	r.Header.Set("X-Ts", strconv.FormatInt(t0.Add(-10*time.Second).Unix(), 10))
	if err := v.Verify(r, []byte(body)); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("replayed signature with a fresh timestamp must fail: %v", err)
	}
}

func TestHMACVerifierMultipleSignatures(t *testing.T) {
	v := NewHMACVerifier("k", "X-Sig")
	v.Prefix = "v1="
	r := signedReq(v, "k", "b", t0)
	r.Header.Set("X-Sig", "v1=deadbeef, "+r.Header.Get("X-Sig"))
	if err := v.Verify(r, []byte("b")); err != nil {
		t.Fatal(err)
	}
}

type evt struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

func TestHandleVerifiesDedupesAndDecodes(t *testing.T) {
	v := NewHMACVerifier("k", "X-Sig")
	store := NewMemoryStore()
	var got []evt
	h := Handle(v, store, func(ctx context.Context, e evt) error { got = append(got, e); return nil })
	send := func(secret, body string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedReq(v, secret, body, t0))
		return rec.Code
	}
	if c := send("k", `{"id":"e1","type":"paid"}`); c != 200 || len(got) != 1 || got[0].Type != "paid" {
		t.Fatalf("%d %v", c, got)
	}
	if c := send("k", `{"id":"e1","type":"paid"}`); c != 200 || len(got) != 1 {
		t.Fatalf("duplicate must be acknowledged but not processed: %d %v", c, got)
	}
	if c := send("k", `{"id":"e2","type":"x"}`); c != 200 || len(got) != 2 {
		t.Fatalf("%d %v", c, got)
	}
	if c := send("bad", `{"id":"e3"}`); c != 401 || len(got) != 2 {
		t.Fatalf("bad signature: %d", c)
	}
	if c := send("k", `not json`); c != 400 {
		t.Fatalf("bad json: %d", c)
	}
	if first, _ := store.Claim(context.Background(), "e3", time.Hour); !first {
		t.Fatal("an unauthenticated event must not be remembered")
	}
}

func TestHandleBadSignatureDoesNotClaimAndHandlerFailureReleases(t *testing.T) {
	v := NewHMACVerifier("k", "X-Sig")
	store := NewMemoryStore()
	fail := true
	calls := 0
	h := Handle(v, store, func(ctx context.Context, e evt) error {
		calls++
		if fail {
			return errors.New("db down")
		}
		return nil
	}, EventID(func(r *http.Request, _ []byte) string { return r.Header.Get("X-Id") }))
	send := func() int {
		rec := httptest.NewRecorder()
		r := signedReq(v, "k", `{}`, t0)
		r.Header.Set("X-Id", "same")
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if c := send(); c != 500 {
		t.Fatalf("%d", c)
	}
	fail = false
	if c := send(); c != 200 || calls != 2 {
		t.Fatalf("retry after failure should be processed: %d calls=%d", c, calls)
	}
	if c := send(); c != 200 || calls != 2 {
		t.Fatalf("now it is a duplicate: %d calls=%d", c, calls)
	}
}

func TestHandleBodyCapAndMethod(t *testing.T) {
	v := NewHMACVerifier("k", "X-Sig")
	h := Handle(v, nil, func(context.Context, evt) error { return nil }, MaxBody(16))
	body := `{"id":"` + strings.Repeat("a", 40) + `"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, signedReq(v, "k", body, t0))
	if rec.Code != 413 {
		t.Fatalf("%d", rec.Code)
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(body))
	r.ContentLength = -1
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 413 {
		t.Fatalf("unknown length: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 405 || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("%d", rec.Code)
	}
}

func TestHandleWithoutStoreProcessesEveryDelivery(t *testing.T) {
	v := NewHMACVerifier("k", "X-Sig")
	n := 0
	h := Handle(v, nil, func(context.Context, evt) error { n++; return nil })
	for i := 0; i < 2; i++ {
		h.ServeHTTP(httptest.NewRecorder(), signedReq(v, "k", `{"id":"same"}`, t0))
	}
	if n != 2 {
		t.Fatalf("n = %d", n)
	}
}

func TestDefaultEventIDSources(t *testing.T) {
	r := httptest.NewRequest("POST", "/", nil)
	if id := defaultEventID(r, []byte(`{"id":"body-id"}`)); id != "body-id" {
		t.Fatal(id)
	}
	r.Header.Set("X-Webhook-Id", "hdr-id")
	if id := defaultEventID(r, []byte(`{"id":"body-id"}`)); id != "hdr-id" {
		t.Fatal(id)
	}
	if id := defaultEventID(httptest.NewRequest("POST", "/", nil), []byte(`[]`)); id != "" {
		t.Fatal(id)
	}
}

func TestMemoryStoreTTL(t *testing.T) {
	s := NewMemoryStore()
	now := t0
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if f, _ := s.Claim(ctx, "a", time.Minute); !f {
		t.Fatal("first claim")
	}
	if f, _ := s.Claim(ctx, "a", time.Minute); f {
		t.Fatal("second claim")
	}
	now = now.Add(2 * time.Minute)
	if f, _ := s.Claim(ctx, "a", time.Minute); !f {
		t.Fatal("expired claim should be first again")
	}
}
