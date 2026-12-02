package auth_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/auth"
)

func login(t *testing.T, c *auth.SessionCookie, prev *http.Cookie, subject string) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/login", nil)
	if prev != nil {
		req.AddCookie(prev)
	}
	if err := c.Login(rec, req, subject, nil); err != nil {
		t.Fatal(err)
	}
	return rec.Result().Cookies()[0]
}

func authenticate(c *auth.SessionCookie, ck *http.Cookie) (string, error) {
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(ck)
	return c.Authenticate(r)
}

func TestLoginEndsThePreviousSession(t *testing.T) {
	c, _ := newCookie(t)
	first := login(t, c, nil, "alice")
	second := login(t, c, first, "bob")
	if first.Value == second.Value {
		t.Fatal("Login reused the session id")
	}
	if sub, err := authenticate(c, first); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("the session from before Login still authenticates as %q (%v)", sub, err)
	}
	if sub, err := authenticate(c, second); err != nil || sub != "bob" {
		t.Fatalf("new session: %q %v", sub, err)
	}
}

func TestTamperedCookiesAreRejected(t *testing.T) {
	c, _ := newCookie(t)
	good := login(t, c, nil, "alice")
	id, mac, _ := strings.Cut(good.Value, ".")
	flip := func(s string, i int) string {
		b := []byte(s)
		b[i] ^= 1
		return string(b)
	}
	for name, v := range map[string]string{
		"truncated mac":  good.Value[:len(good.Value)-1],
		"extended mac":   good.Value + "A",
		"flipped mac":    id + "." + flip(mac, 3),
		"flipped id":     flip(id, 0) + "." + mac,
		"truncated id":   id[1:] + "." + mac,
		"mac only":       "." + mac,
		"id only":        id,
		"double signed":  good.Value + "." + mac,
		"padded base64":  good.Value + "=",
		"mac of nothing": "." + strings.Repeat("A", len(mac)),
	} {
		if sub, err := authenticate(c, &http.Cookie{Name: good.Name, Value: v}); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s: authenticated as %q (%v)", name, sub, err)
		}
	}
}
