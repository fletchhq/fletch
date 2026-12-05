package resend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/mail/mailtest"
)

const testKey = "re_test_key_123"

type fake struct {
	mu   sync.Mutex
	last map[string]any
	srv  *httptest.Server
}

func newFake(t *testing.T) *fake {
	t.Helper()

	f := &fake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"statusCode":401,"name":"validation_error","message":"API key is invalid"}`))
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("bad JSON: %v", err)
		}
		f.mu.Lock()
		f.last = body
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"abc"}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestConformance(t *testing.T) {
	mailtest.Run(t, func(t *testing.T) mail.Mailer {
		t.Helper()

		f := newFake(t)
		return New(APIKey(testKey), Endpoint(f.srv.URL), HTTPClient(f.srv.Client()))
	})
}

func TestPayload(t *testing.T) {
	f := newFake(t)
	err := New(APIKey(testKey), Endpoint(f.srv.URL)).Send(context.Background(), mail.Message{
		From: "A <a@example.com>", To: []string{"b@example.com", "c@example.com"},
		CC: []string{"d@example.com"}, BCC: []string{"e@example.com"},
		Subject: "S", Text: "t", HTML: "<p>h</p>",
		Headers: map[string]string{"X-One": "1", "Reply-To": "r@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(f.last); err != nil {
		t.Fatalf("enc.Encode: %v", err)
	}
	b := bytes.TrimSpace(buf.Bytes())
	want := `{"bcc":["e@example.com"],"cc":["d@example.com"],"from":"A <a@example.com>","headers":{"X-One":"1"},"html":"<p>h</p>","reply_to":"r@example.com","subject":"S","text":"t","to":["b@example.com","c@example.com"]}`
	if string(b) != want {
		t.Fatalf("payload:\n got %s\nwant %s", b, want)
	}
}

func TestErrors(t *testing.T) {
	f := newFake(t)
	msg := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "x"}
	err := New(APIKey("wrong"), Endpoint(f.srv.URL)).Send(context.Background(), msg)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 401 || ae.Name != "validation_error" || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("err = %v", err)
	}
	if err := New(Endpoint(f.srv.URL)).Send(context.Background(), msg); err != errNoKey {
		t.Fatalf("err = %v", err)
	}
}

func TestDescribeRedactsKey(t *testing.T) {
	d := New(APIKey(testKey)).Describe()
	for k, v := range d.Settings {
		if strings.Contains(v, testKey) {
			t.Errorf("%s leaks key", k)
		}
	}
	if d.Settings["api_key"] != mail.Redacted || d.Settings["endpoint"] != DefaultEndpoint {
		t.Fatalf("settings = %v", d.Settings)
	}
}

func TestDescribeRedactsEndpointURL(t *testing.T) {
	d := New(Endpoint("https://user:qa-password@example.invalid/api?token=qa-token")).Describe()
	got := d.Settings["endpoint"]
	if strings.Contains(got, "qa-password") || strings.Contains(got, "qa-token") {
		t.Fatalf("endpoint leaked: %q", got)
	}
	if got != "https://example.invalid/api" {
		t.Fatalf("endpoint = %q", got)
	}
}

func TestRedirectFailsClosed(t *testing.T) {
	var hits int
	var mu sync.Mutex
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
	}))
	defer target.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer src.Close()
	msg := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "x"}
	if err := New(APIKey(testKey), Endpoint(src.URL)).Send(context.Background(), msg); err == nil {
		t.Fatal("expected error")
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Fatalf("redirect target received %d requests", hits)
	}
}

func TestPayloadAttachments(t *testing.T) {
	f := newFake(t)
	err := New(APIKey(testKey), Endpoint(f.srv.URL)).Send(context.Background(), mail.Message{
		From: "a@example.com", To: []string{"b@example.com"}, Text: "t",
		Attachments: []mail.Attachment{{Filename: "a.pdf", ContentType: "application/pdf", Data: []byte("pdf")}, {Filename: "b.bin", Data: []byte{0xff}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(f.last["attachments"])
	if want := `[{"content":"cGRm","content_type":"application/pdf","filename":"a.pdf"},{"content":"/w==","content_type":"application/octet-stream","filename":"b.bin"}]`; string(b) != want {
		t.Fatalf("attachments:\n got %s\nwant %s", b, want)
	}
}

func TestInvalidAttachmentIsRejectedBeforeSending(t *testing.T) {
	f := newFake(t)
	for _, a := range []mail.Attachment{
		{Filename: "", Data: []byte("x")},
		{Filename: "a\nb", Data: []byte("x")},
		{Filename: "a.txt", ContentType: "bad type", Data: []byte("x")},
	} {
		err := New(APIKey(testKey), Endpoint(f.srv.URL)).Send(context.Background(), mail.Message{
			From: "a@example.com", To: []string{"b@example.com"}, Text: "t", Attachments: []mail.Attachment{a},
		})
		if !errors.Is(err, mail.ErrInvalidMessage) {
			t.Errorf("%+v: err = %v", a, err)
		}
	}
	if f.last != nil {
		t.Fatal("an invalid message reached Resend")
	}
}
