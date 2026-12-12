package resend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"fletch.page/mail"
)

func TestReceiptPayloadAndKeys(t *testing.T) {
	msg := deliveryMsg()
	msg.Headers = map[string]string{"Reply-To": "reply@example.test", "X-Test": "1"}
	msg.Attachments = []mail.Attachment{{Filename: "doc", Data: []byte("data")}}
	var mu sync.Mutex
	var payload string
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		key := r.Header.Get("Idempotency-Key")
		if err != nil || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+testKey || (key == "" && r.Header.Values("Idempotency-Key") != nil) {
			t.Error("bad request")
		}
		mu.Lock()
		defer mu.Unlock()
		if payload == "" {
			payload = string(b)
		}
		if string(b) != payload || !strings.Contains(payload, `"reply_to"`) || !strings.Contains(payload, `"attachments"`) {
			t.Errorf("payload changed: %s", b)
		}
		seen[key]++
		_, _ = fmt.Fprintf(w, `{"id":"accepted-%s"}`, key)
	}))
	defer srv.Close()
	m := New(APIKey(testKey), Endpoint(srv.URL))
	if err := m.Send(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	keys := []string{"", "tenant:1", "tenant:2", strings.Repeat("x", 256)}
	var wg sync.WaitGroup
	for _, key := range keys {
		wg.Go(func() {
			got, err := m.SendWithReceipt(t.Context(), msg, mail.SendOptions{IdempotencyKey: key})
			if err != nil || got.Status != mail.DeliverySent || got.MessageID != "accepted-"+key {
				t.Errorf("receipt %v: %v", got, err)
			}
		})
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != len(keys) || seen[""] != 2 {
		t.Fatal(seen)
	}
}

func TestReceiptPreflight(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("request reached provider") }))
	defer srv.Close()
	m := New(APIKey(testKey), Endpoint(srv.URL))
	check := func(ctx context.Context, msg mail.Message, key string, want error) {
		t.Helper()
		got, err := m.SendWithReceipt(ctx, msg, mail.SendOptions{IdempotencyKey: key})
		if err == nil || got.Status != mail.DeliveryNotSent || (want != nil && !errors.Is(err, want)) {
			t.Errorf("%q: %v %v", key, got, err)
		}
	}
	for _, key := range []string{"a b", "x\t", "x\r\n", "ø", "\x7f", strings.Repeat("x", 257)} {
		check(t.Context(), deliveryMsg(), key, nil)
	}
	msg := deliveryMsg()
	msg.Headers = map[string]string{"idempotency-KEY": "secret"}
	check(t.Context(), msg, "", mail.ErrInvalidMessage)
	check(t.Context(), msg, "other", mail.ErrInvalidMessage)
	check(t.Context(), mail.Message{}, "", mail.ErrInvalidMessage)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check(ctx, deliveryMsg(), "", context.Canceled)
}

func TestReceiptResponses(t *testing.T) {
	const uncertain = mail.DeliveryUncertain
	const refused = mail.DeliveryNotSent
	for _, tc := range []struct {
		code       int
		body, name string
		want       mail.DeliveryState
	}{
		{204, "", "", uncertain}, {200, "{", "", uncertain}, {200, `{}`, "", uncertain}, {200, `{"id":" "}`, "", uncertain},
		{200, `{"id":"ok"} {}`, "", uncertain}, {200, `{"id":"ok"}` + strings.Repeat(" ", 1<<20), "", uncertain},
		{400, "raw-private", "", refused}, {401, `{"name":"` + testKey + `","message":"private"}`, "", refused},
		{409, "", "invalid_idempotent_request", uncertain}, {409, "", "concurrent_idempotent_requests", uncertain},
		{429, strings.Repeat(" ", 64<<10) + `{"name":"over_limit"}`, "", refused}, {408, "", "", uncertain}, {503, "", "", uncertain},
	} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(tc.code)
			if tc.name != "" {
				_, _ = fmt.Fprintf(w, `{"name":%q,"message":"private"}`, tc.name)
			} else {
				_, _ = io.WriteString(w, tc.body)
			}
		}))
		m := New(APIKey(testKey), Endpoint(srv.URL))
		got, err := m.SendWithReceipt(t.Context(), deliveryMsg(), mail.SendOptions{IdempotencyKey: "tenant:1"})
		if hits.Load() != 1 || got.MessageID != "" || got.Status != tc.want || state(t, err) != tc.want {
			t.Errorf("%d: %v %v", tc.code, got, err)
		}
		if tc.code/100 == 2 {
			if err := m.Send(t.Context(), deliveryMsg()); err != nil {
				t.Error(err)
			}
		} else {
			checkAPIError(t, err, tc.code, tc.name)
		}
		srv.Close()
	}
}

func checkAPIError(t *testing.T, err error, code int, name string) {
	t.Helper()
	var api *APIError
	if !errors.As(err, &api) || api.Status != code || api.Name != name || api.Message != "" || strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "private") {
		t.Errorf("%d: %#v %v", code, api, err)
	}
}

func TestReceiptConnectionLoss(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		_ = c.Close()
	}))
	m := New(APIKey(testKey), Endpoint(srv.URL))
	for _, want := range []mail.DeliveryState{mail.DeliveryUncertain, mail.DeliveryNotSent} {
		got, err := m.SendWithReceipt(t.Context(), deliveryMsg(), mail.SendOptions{})
		srv.Close()
		if got.Status != want || state(t, err) != want {
			t.Fatalf("%v %v", got, err)
		}
	}
}

func TestReceiptInterruptedResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"id":"accepted"}`)
		w.(http.Flusher).Flush()
		if r.Header.Get("Idempotency-Key") == "cancel" {
			cancel()
		}
	}))
	defer srv.Close()
	m := New(APIKey(testKey), Endpoint(srv.URL))
	for _, key := range []string{"truncated", "cancel"} {
		got, err := m.SendWithReceipt(ctx, deliveryMsg(), mail.SendOptions{IdempotencyKey: key})
		if got.Status != mail.DeliveryUncertain || got.MessageID != "" || state(t, err) != got.Status {
			t.Fatalf("%s: %v %v", key, got, err)
		}
	}
}
