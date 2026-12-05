package postmark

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

const testToken = "server-token-123"

type fake struct {
	mu   sync.Mutex
	last map[string]any
	srv  *httptest.Server
}

func newFake(t *testing.T) *fake {
	t.Helper()

	f := &fake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("X-Postmark-Server-Token") != testToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ErrorCode":10,"Message":"Bad or missing Server API token."}`))
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("bad JSON: %v", err)
		}
		f.mu.Lock()
		f.last = body
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"ErrorCode":0,"Message":"OK"}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestConformance(t *testing.T) {
	mailtest.Run(t, func(t *testing.T) mail.Mailer {
		t.Helper()

		f := newFake(t)
		return New(Token(testToken), Endpoint(f.srv.URL), HTTPClient(f.srv.Client()))
	})
}

func TestPayload(t *testing.T) {
	f := newFake(t)
	m := New(Token(testToken), Endpoint(f.srv.URL), MessageStream("outbound"))
	err := m.Send(context.Background(), mail.Message{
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
	want := `{"Bcc":"e@example.com","Cc":"d@example.com","From":"A <a@example.com>","Headers":[{"Name":"X-One","Value":"1"}],"HtmlBody":"<p>h</p>","MessageStream":"outbound","ReplyTo":"r@example.com","Subject":"S","TextBody":"t","To":"b@example.com, c@example.com"}`
	if string(b) != want {
		t.Fatalf("payload:\n got %s\nwant %s", b, want)
	}
}

func TestErrors(t *testing.T) {
	f := newFake(t)
	msg := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "x"}
	err := New(Token("wrong"), Endpoint(f.srv.URL)).Send(context.Background(), msg)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 401 || ae.Code != 10 || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("err = %v", err)
	}
	if err := New(Endpoint(f.srv.URL)).Send(context.Background(), msg); err != errNoToken {
		t.Fatalf("err = %v", err)
	}
}

func TestDescribeRedactsToken(t *testing.T) {
	d := New(Token(testToken), MessageStream("s")).Describe()
	for k, v := range d.Settings {
		if strings.Contains(v, testToken) {
			t.Errorf("%s leaks token", k)
		}
	}
	if d.Settings["token"] != mail.Redacted || d.Settings["endpoint"] != DefaultEndpoint {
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
	if err := New(Token(testToken), Endpoint(src.URL)).Send(context.Background(), msg); err == nil {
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
	err := New(Token(testToken), Endpoint(f.srv.URL)).Send(context.Background(), mail.Message{
		From: "a@example.com", To: []string{"b@example.com"}, Text: "t",
		Attachments: []mail.Attachment{{Filename: "a.pdf", ContentType: "application/pdf", Data: []byte("pdf")}, {Filename: "b.bin", Data: []byte{0xff}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(f.last["Attachments"])
	if want := `[{"Content":"cGRm","ContentType":"application/pdf","Name":"a.pdf"},{"Content":"/w==","ContentType":"application/octet-stream","Name":"b.bin"}]`; string(b) != want {
		t.Fatalf("attachments:\n got %s\nwant %s", b, want)
	}
}
