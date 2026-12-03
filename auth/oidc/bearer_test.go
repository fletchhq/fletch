package oidc

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
)

func newBearer(t *testing.T, h *harness, opts ...BearerOption) *BearerAuthenticator {
	t.Helper()
	b, err := NewBearer(h.idp.srv.URL, append([]BearerOption{
		BearerAudiences("api-client"), BearerHTTPClient(h.idp.srv.Client()), BearerClock(h.clock.Now),
	}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (h *harness) accessToken(mutate func(map[string]any)) string {
	h.t.Helper()
	now := h.clock.Now()
	claims := map[string]any{
		"iss": h.idp.srv.URL, "sub": "user-123", "client_id": "api-client", "token_use": "access",
		"scope": "orders/read orders/write", "cognito:groups": []string{"admin", "billing"},
		"exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(), "auth_time": now.Add(-time.Minute).Unix(),
	}
	if mutate != nil {
		mutate(claims)
	}
	k := h.idp.signer
	return encodeJWT(h.t, k, map[string]any{"alg": k.alg, "kid": k.kid, "typ": "JWT"}, claims)
}

func bearerReq(tok string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api", nil)
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return r
}

func TestBearerCognitoAccessToken(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	b := newBearer(t, h, RequireScopes("orders/read"))
	sess, err := b.AuthenticateSession(bearerReq(h.accessToken(nil)))
	if err != nil {
		t.Fatal(err)
	}
	if sess.Subject != "user-123" || sess.Data["roles"] != "admin billing" || sess.Data["scope"] != "orders/read orders/write" ||
		!sess.AuthTime.Equal(h.clock.Now().Add(-time.Minute)) {
		t.Fatalf("session = %+v", sess)
	}

	var got auth.Session
	mw := auth.SessionMiddleware(b)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = auth.SessionFromContext(r.Context())
	}))
	mw.ServeHTTP(httptest.NewRecorder(), bearerReq(h.accessToken(nil)))
	if got.Subject != "user-123" {
		t.Fatalf("middleware session = %+v", got)
	}
}

func TestBearerRejections(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	b := newBearer(t, h, RequireScopes("orders/read"))
	cases := []struct {
		name   string
		tok    string
		forbid bool
	}{
		{"no header", "", false},
		{"garbage", "not.a.jwt", false},
		{"wrong issuer", h.accessToken(func(c map[string]any) { c["iss"] = "https://evil.example" }), false},
		{"expired", h.accessToken(func(c map[string]any) { c["exp"] = h.clock.Now().Add(-time.Hour).Unix() }), false},
		{"id token", h.accessToken(func(c map[string]any) { c["token_use"] = "id" }), false},
		{"other audience", h.accessToken(func(c map[string]any) { c["client_id"] = "someone-else" }), false},
		{"tampered", h.accessToken(nil)[:20] + "x" + h.accessToken(nil)[21:], false},
		{"missing scope", h.accessToken(func(c map[string]any) { c["scope"] = "orders/write" }), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := b.Authenticate(bearerReq(c.tok))
			if !errors.Is(err, auth.ErrUnauthenticated) {
				t.Fatalf("err = %v, want ErrUnauthenticated", err)
			}
			if errors.Is(err, auth.ErrForbidden) != c.forbid {
				t.Fatalf("err = %v, forbidden want %v", err, c.forbid)
			}
		})
	}

	aud := newBearer(t, h)
	if _, err := aud.Authenticate(bearerReq(h.accessToken(func(c map[string]any) {
		delete(c, "client_id")
		c["aud"] = []string{"api-client"}
	}))); err != nil {
		t.Fatalf("aud claim: %v", err)
	}
	if _, err := NewBearer(h.idp.srv.URL); err == nil {
		t.Fatal("NewBearer without an audience")
	}
	if strings.Contains(b.Describe().Settings["issuer"], "?") {
		t.Fatal("issuer not redacted")
	}
}

func TestStepUpMaxAgeAndACR(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	authTime := h.clock.Now().Add(-10 * time.Minute)
	h.idp.mutate = func(_, c map[string]any) {
		c["auth_time"] = authTime.Unix()
		c["amr"] = []string{"pwd", "mfa"}
		c["acr"] = "urn:mfa"
	}
	stepUp := func(maxAge time.Duration, acr ...string) *httptest.ResponseRecorder {
		rec := serve(h.p.StepUpHandler(maxAge, acr...), http.MethodGet, "/auth/step-up")
		if rec.Code != http.StatusFound {
			t.Fatalf("step-up status %d", rec.Code)
		}
		u, _ := url.Parse(rec.Header().Get("Location"))
		if u.Query().Get("prompt") != "login" || u.Query().Get("max_age") != strconv.Itoa(int(maxAge/time.Second)) {
			t.Fatalf("step-up query = %v", u.Query())
		}
		if got := u.Query().Get("acr_values"); got != strings.Join(acr, " ") {
			t.Fatalf("acr_values = %q", got)
		}
		return h.callback(h.authorize(u), cookieNamed(rec, "fletch_oidc_flow"))
	}

	h.expectRejected(stepUp(5*time.Minute), ErrToken, "max_age")
	h.expectRejected(stepUp(time.Hour, "urn:hardware-key"), ErrToken, "acr")

	rec := stepUp(time.Hour, "urn:mfa")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("callback = %d: %v", rec.Code, h.lastErr)
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(cookieNamed(rec, "fletch_session"))
	sess, err := h.p.cookie.AuthenticateSession(r)
	if err != nil || !sess.AuthTime.Equal(time.Unix(authTime.Unix(), 0)) || !slices.Equal(sess.AMR, []string{"pwd", "mfa"}) {
		t.Fatalf("session = %+v, %v", sess, err)
	}

	h.idp.mutate = nil
	h.expectRejected(stepUp(time.Hour), ErrToken, "auth_time required")
}

func TestLoginOptionsSendPromptAndMaxAge(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0), WithPrompt("consent"), WithMaxAge(0), WithACRValues("urn:mfa"))
	_, u := h.login("")
	q := u.Query()
	if q.Get("prompt") != "consent" || q.Get("max_age") != "0" || q.Get("acr_values") != "urn:mfa" {
		t.Fatalf("query = %v", q)
	}
	_, plain := newHarness(t, newRSAKey(t, "rsa-1", 0)).login("")
	if plain.Query().Has("prompt") || plain.Query().Has("max_age") || plain.Query().Has("acr_values") {
		t.Fatalf("default login sends step-up parameters: %v", plain.Query())
	}
}
