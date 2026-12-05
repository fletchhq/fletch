package converse_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai/converse"
)

func TestLinkerSignsAndVerifies(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	secret := []byte(strings.Repeat("s", 32))
	l, err := converse.NewLinker(secret, "https://app.test/link?src=chat", converse.LinkClock(func() time.Time { return now }), converse.LinkTTL(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(l.URL("slack", "U1"))
	if u.Query().Get("src") != "chat" {
		t.Errorf("base query lost: %s", u)
	}
	if p, user, err := l.Verify(u.Query()); err != nil || p != "slack" || user != "U1" {
		t.Fatalf("verify = %q %q %v", p, user, err)
	}
	for name, edit := range map[string]func(url.Values){
		"user":     func(q url.Values) { q.Set("user", "U2") },
		"platform": func(q url.Values) { q.Set("platform", "telegram") },
		"exp":      func(q url.Values) { q.Set("exp", "9999999999") },
		"sig":      func(q url.Values) { q.Set("sig", q.Get("sig")[1:]) },
		"no sig":   func(q url.Values) { q.Del("sig") },
	} {
		q := u.Query()
		edit(q)
		if _, _, err := l.Verify(q); err != converse.ErrLinkInvalid {
			t.Errorf("tampered %s: %v", name, err)
		}
	}
	other, _ := converse.NewLinker([]byte(strings.Repeat("o", 32)), "https://app.test/link")
	if _, _, err := other.Verify(u.Query()); err != converse.ErrLinkInvalid {
		t.Errorf("other secret: %v", err)
	}
	now = now.Add(time.Minute)
	if _, _, err := l.Verify(u.Query()); err != converse.ErrLinkExpired {
		t.Errorf("expired: %v", err)
	}
	if _, err := converse.NewLinker([]byte("short"), "https://x"); err == nil {
		t.Error("short secret accepted")
	}
}

func TestLinkHandler(t *testing.T) {
	l, _ := converse.NewLinker([]byte(strings.Repeat("s", 32)), "https://app.test/link")
	links := converse.MemoryLinks()
	h := l.Handler(links, func(r *http.Request) string { return r.Header.Get("X-User") })
	link, _ := url.Parse(l.URL("slack", "U<1>"))

	do := func(method, target string, body url.Values, hdr map[string]string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != nil {
			r = httptest.NewRequest(method, target, strings.NewReader(body.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		} else {
			r = httptest.NewRequest(method, target, nil)
		}
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := do("GET", link.RequestURI(), nil, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous GET = %d", w.Code)
	}
	w := do("GET", link.RequestURI(), nil, map[string]string{"X-User": "user_1"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "U&lt;1&gt;") || !strings.Contains(w.Body.String(), `method="post"`) {
		t.Fatalf("GET = %d %s", w.Code, w.Body)
	}
	if u, _ := links.User(ctx, "slack", "U<1>"); u != "" {
		t.Fatal("GET linked the account")
	}
	if w := do("POST", "/link", link.Query(), map[string]string{"X-User": "user_1", "Sec-Fetch-Site": "cross-site"}); w.Code != http.StatusForbidden {
		t.Errorf("cross-site POST = %d", w.Code)
	}
	bad := link.Query()
	bad.Set("user", "U2")
	if w := do("POST", "/link", bad, map[string]string{"X-User": "user_1"}); w.Code != http.StatusForbidden {
		t.Errorf("tampered POST = %d", w.Code)
	}
	if w := do("POST", "/link", link.Query(), map[string]string{"X-User": "user_1", "Sec-Fetch-Site": "same-origin"}); w.Code != 200 {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	if u, _ := links.User(ctx, "slack", "U<1>"); u != "user_1" {
		t.Errorf("linked = %q", u)
	}
}
