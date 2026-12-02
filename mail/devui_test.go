package mail_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/mail"
)

func devMsg(subject string) mail.Message {
	return mail.Message{From: "App <app@example.com>", To: []string{"u@example.com"}, Subject: subject, Text: "plain body", HTML: "<p>html body</p>", Headers: map[string]string{"X-Test": "1"}}
}

func devGet(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func TestDevMailboxListsNewestFirst(t *testing.T) {
	o := mail.Outbox()
	h := o.Handler()
	if body := devGet(h, "/").Body.String(); !strings.Contains(body, "No messages yet") {
		t.Errorf("empty inbox: %s", body)
	}
	for _, s := range []string{"first message", "second message"} {
		if err := o.Send(context.Background(), devMsg(s)); err != nil {
			t.Fatal(err)
		}
	}
	rec := devGet(h, "/")
	body := rec.Body.String()
	a, b := strings.Index(body, "second message"), strings.Index(body, "first message")
	if rec.Code != 200 || a < 0 || b < 0 || a > b {
		t.Fatalf("order: second at %d, first at %d (code %d)", a, b, rec.Code)
	}
	for _, want := range []string{"u@example.com", "App &lt;app@example.com&gt;", `href="?id=2"`, `href="?id=1"`} {
		if !strings.Contains(body, want) {
			t.Errorf("list misses %q:\n%s", want, body)
		}
	}
	if mail.DevHandler(o) == nil {
		t.Error("DevHandler returned nil")
	}
}

func TestDevMailboxShowsOneMessage(t *testing.T) {
	o := mail.Outbox()
	o.Send(context.Background(), devMsg("welcome"))
	rec := devGet(o.Handler(), "/?id=1")
	body := rec.Body.String()
	for _, want := range []string{"welcome", "plain body", "X-Test", `sandbox=""`, "&lt;p&gt;html body&lt;/p&gt;", "text/html"} {
		if !strings.Contains(body+rec.Header().Get("Content-Type"), want) {
			t.Errorf("message page misses %q:\n%s", want, body)
		}
	}
	for _, id := range []string{"0", "2", "x", "-1"} {
		if rec := devGet(o.Handler(), "/?id="+id); rec.Code != http.StatusNotFound {
			t.Errorf("id %q = %d, want 404", id, rec.Code)
		}
	}
}

func TestDevMailboxEscapesEverything(t *testing.T) {
	o := mail.Outbox()
	evil := `"><script>alert(1)</script>`
	m := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Subject: evil, Text: evil, HTML: `<img src=x onerror=alert(1)>" onload="x`, Headers: map[string]string{"X-Evil": evil}}
	if err := o.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/", "/?id=1"} {
		rec := devGet(o.Handler(), target)
		body := rec.Body.String()
		if strings.Contains(body, "<script>") || strings.Contains(body, "<img") || strings.Contains(body, `" onload="`) {
			t.Errorf("%s leaks markup:\n%s", target, body)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'none'") {
			t.Errorf("CSP = %q", csp)
		}
	}
}

func TestDevMailboxClear(t *testing.T) {
	o := mail.Outbox()
	o.Send(context.Background(), devMsg("x"))
	h := o.Handler()

	post := func(form url.Values, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/dev/mail", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(url.Values{"action": {"clear"}}, "https://evil.example"); rec.Code != http.StatusForbidden || len(o.Messages()) != 1 {
		t.Fatalf("cross-origin clear: %d, %d messages", rec.Code, len(o.Messages()))
	}
	if rec := post(url.Values{"action": {"nope"}}, ""); rec.Code != http.StatusBadRequest || len(o.Messages()) != 1 {
		t.Fatalf("bad action: %d", rec.Code)
	}
	rec := post(url.Values{"action": {"clear"}}, "http://example.com")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "?" || len(o.Messages()) != 0 {
		t.Fatalf("clear: %d %q, %d messages", rec.Code, rec.Header().Get("Location"), len(o.Messages()))
	}
	if rec := httptest.NewRecorder(); true {
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("DELETE = %d", rec.Code)
		}
	}
}
