package webhook

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"
)

// A replay of a signed delivery inside the tolerance window, with an
// unsigned ID header changed, is still one event.
func TestReplayWithNewUnsignedIDHeaderIsDeduplicated(t *testing.T) {
	v := NewHMACVerifier("k", "X-Sig")
	v.TimestampHeader = "X-Ts"
	v.Now = func() time.Time { return t0 }
	for _, body := range []string{`{"id":"evt_9","type":"paid"}`, `{"type":"paid","amount":5}`} {
		calls := 0
		h := Handle(v, NewMemoryStore(), func(context.Context, evt) error { calls++; return nil })
		for _, hdr := range []string{"Webhook-Id", "X-Event-Id", "X-Webhook-Id"} {
			for _, id := range []string{"a", "b"} {
				r := signedReq(v, "k", body, t0)
				r.Header.Set(hdr, id)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				if rec.Code != 200 {
					t.Fatalf("%s %s=%s: %d", body, hdr, id, rec.Code)
				}
			}
		}
		if calls != 1 {
			t.Fatalf("%s: handler ran %d times for one signed delivery", body, calls)
		}
	}
}

func TestSignedEventIDNamesOnlySignedBytes(t *testing.T) {
	v := NewHMACVerifier("k", "X-Sig")
	v.TimestampHeader = "X-Ts"
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Webhook-Id", "hdr")
	r.Header.Set("X-Ts", "100")
	if id := v.SignedEventID(r, []byte(`{"id":"body-id"}`)); id != "body-id" {
		t.Fatal(id)
	}
	a := v.SignedEventID(r, []byte(`{"n":1}`))
	r.Header.Set("X-Ts", "101")
	if b := v.SignedEventID(r, []byte(`{"n":1}`)); a == "" || a == b || a == "hdr" {
		t.Fatalf("hash ids %q %q", a, b)
	}
}
