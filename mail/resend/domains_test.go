package resend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fletch.page/mail"
)

func TestDomainLifecycle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer domain-key" || r.Header.Get("Idempotency-Key") != "" {
			t.Error("bad credentials")
		}
		switch r.Method + " " + r.RequestURI {
		case "POST /v1/domains":
			if string(b) != `{"name":"mail.example.test"}` {
				t.Errorf("body: %s", b)
			}
			_, _ = io.WriteString(w, `{"id":"d-1","name":"MAIL.example.test"}`)
		case "GET /v1/domains/d-1":
			_, _ = io.WriteString(w, `{"id":"d-1","name":"mail.example.test","status":"future","records":[{"record":"DKIM","type":"CNAME","name":"s._domainkey","value":"target","status":"new","ttl":"Auto"},{"type":"MX","priority":0},{"type":"OTHER"}]}`)
		case "POST /v1/domains/d-1/verify":
			_, _ = io.WriteString(w, `{"object":"domain","id":"d-1"}`)
		case "DELETE /v1/domains/d-1":
			_, _ = io.WriteString(w, `{"object":"domain","id":"d-1","deleted":true}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	for _, m := range []*Mailer{New(APIKey("domain-key"), Endpoint(srv.URL+"/v1/emails")), New(APIKey("domain-key"), Endpoint(srv.URL+"/send"), DomainsEndpoint(srv.URL+"/v1/domains/"))} {
		ctx := t.Context()
		d, err := m.CreateDomain(ctx, "mail.example.test")
		if err != nil || d.ID != "d-1" {
			t.Fatal(d, err)
		}
		if err := m.VerifyDomain(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		got, err := m.GetDomain(ctx, d.ID)
		if err != nil || got.Status != "future" || len(got.Records) != 3 {
			t.Fatal(got, err)
		}
		r := got.Records
		if r[0] != (mail.DomainRecord{Record: "DKIM", Type: "CNAME", Name: "s._domainkey", Value: "target", Status: "new", TTL: "Auto"}) || r[1].Type != "MX" || r[1].Priority == nil || *r[1].Priority != 0 || r[2].Type != "OTHER" {
			t.Fatal(r)
		}
		if err := m.DeleteDomain(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDomainPreflight(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }))
	defer srv.Close()
	m := New(APIKey(testKey), Endpoint(srv.URL+"/emails"))
	for _, name := range []string{"", "bad/name.test", "a..test", "a.test.", "-a.test", "a-.test", "ø.test", "a_test", "127.0.0.1", strings.Repeat("a", 64) + ".test"} {
		if _, err := m.CreateDomain(t.Context(), name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, id := range []string{"", ".", "..", "a/b", "a\\b", "%2f", "x\n", "a b", "x?y", "x#y"} {
		if err := m.DeleteDomain(t.Context(), id); err == nil {
			t.Errorf("accepted %q", id)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := m.GetDomain(ctx, "id"); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if u, err := New().domainURL(); err != nil || u != "https://api.resend.com/domains" {
		t.Error(u, err)
	}
	for _, suffix := range []string{"/send", "/emails?token=private", "/emails#fragment", "/a/../emails", "/a%2Fb/emails"} {
		if u, err := New(Endpoint(srv.URL + suffix)).domainURL(); err == nil {
			t.Errorf("unsafe derivation: %s", u)
		}
	}
}

func TestDomainResponses(t *testing.T) {
	for _, tc := range []struct {
		op, body string
		code     int
	}{
		{"create", `{}`, 200}, {"create", `{"id":"a","name":"other.test"}`, 200}, {"create", `{"id":"../x"}`, 200},
		{"get", `{"id":"wrong"}`, 200}, {"get", `{"id":"d","name":"bad/name"}`, 200}, {"get", `{"id":"d"}` + strings.Repeat(" ", 1<<20), 200},
		{"verify", `{"id":"wrong"}`, 200}, {"verify", "", 204}, {"delete", `{"id":"d"}`, 200}, {"delete", `{"id":"d","deleted":false}`, 200}, {"delete", `{"id":"wrong","deleted":true}`, 200},
		{"delete", `{"message":"private"}`, 403}, {"get", `private`, 500},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.body)
		}))
		m := New(APIKey(testKey), DomainsEndpoint(srv.URL))
		var err error
		switch tc.op {
		case "create":
			_, err = m.CreateDomain(t.Context(), "mail.example.test")
		case "get":
			_, err = m.GetDomain(t.Context(), "d")
		case "verify":
			err = m.VerifyDomain(t.Context(), "d")
		case "delete":
			err = m.DeleteDomain(t.Context(), "d")
		}
		srv.Close()
		var de *mail.DeliveryError
		if err == nil || errors.As(err, &de) {
			t.Errorf("%s: %v", tc.op, err)
		}
		if tc.code >= 400 {
			checkAPIError(t, err, tc.code, "")
		}
	}
}

func TestSecretCallsRefuseRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed redirect") }))
	defer target.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer src.Close()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	m := New(APIKey(testKey), Endpoint(src.URL+"/emails"), HTTPClient(c))
	got, err := m.SendWithReceipt(t.Context(), deliveryMsg(), mail.SendOptions{IdempotencyKey: "secret"})
	if got.Status != mail.DeliveryNotSent {
		t.Error(got)
	}
	checkAPIError(t, err, 307, "")
	checkAPIError(t, m.DeleteDomain(t.Context(), "d"), 307, "")
	if c.CheckRedirect(nil, nil) != nil {
		t.Error("changed caller client")
	}
}
