package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/authtest"
)

var secret = []byte("0123456789abcdef0123456789abcdef")

func TestMemorySessions(t *testing.T) {
	authtest.RunSessions(t, func(_ *testing.T, now func() time.Time) auth.SessionStore {
		return auth.MemorySessions(auth.WithClock(now))
	})
}

func TestMemoryUserSessions(t *testing.T) {
	authtest.RunUserSessions(t, func(_ *testing.T, now func() time.Time) auth.UserSessionStore {
		return auth.MemorySessions(auth.WithClock(now)).(auth.UserSessionStore)
	})
}

func TestDBSessionsRejectsBadConfigWithoutIO(t *testing.T) {
	if _, err := auth.DBSessions(nil).Load(context.Background(), "x"); err == nil {
		t.Fatal("nil db accepted")
	}
}

func TestUserContext(t *testing.T) {
	ctx := context.Background()
	if _, ok := auth.User(ctx); ok {
		t.Fatal("user on empty context")
	}
	got, ok := auth.User(auth.WithUser(ctx, "u1"))
	if !ok || got != "u1" {
		t.Fatalf("got %q %v", got, ok)
	}
}

func TestNoAuth(t *testing.T) {
	a := auth.NoAuth()
	if s, err := a.Authenticate(httptest.NewRequest("GET", "/", nil)); err != nil || s != "" {
		t.Fatalf("%q %v", s, err)
	}
	if a.Describe().Provider != "auth.noauth" {
		t.Fatal("provider")
	}
}

func TestPasswordHasher(t *testing.T) {
	h := auth.NewPasswordHasher(auth.WithArgon2(8, 1, 1))
	enc, err := h.Hash("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enc, "$argon2id$v=19$m=8,t=1,p=1$") {
		t.Fatalf("encoded = %s", enc)
	}
	if ok, err := h.Verify("correct horse", enc); err != nil || !ok {
		t.Fatalf("verify good: %v %v", ok, err)
	}
	if ok, err := h.Verify("wrong", enc); err != nil || ok {
		t.Fatalf("verify bad: %v %v", ok, err)
	}
	enc2, _ := h.Hash("correct horse")
	if enc == enc2 {
		t.Fatal("salt reused")
	}
	other := auth.NewPasswordHasher(auth.WithArgon2(16, 2, 1))
	if ok, err := other.Verify("correct horse", enc); err != nil || !ok {
		t.Fatalf("hash params must travel with the hash: %v %v", ok, err)
	}
	for _, bad := range []string{"", "plain", "$argon2id$v=19$m=8,t=1,p=1$AAAA", "$bcrypt$v=19$m=8,t=1,p=1$AAAA$BBBB",
		"$argon2id$v=19$m=0,t=1,p=1$AAAA$BBBB", "$argon2id$v=19$m=99999999,t=1,p=1$AAAA$BBBB", "$argon2id$v=19$m=8,t=1,p=1$!!$BBBB"} {
		if _, err := h.Verify("x", bad); !errors.Is(err, auth.ErrInvalidHash) {
			t.Errorf("Verify(%q) err = %v", bad, err)
		}
	}
	d := h.Describe()
	if d.Settings["hash"] != "argon2id" || d.Provider == "" {
		t.Fatalf("describe = %+v", d)
	}
}

func newCookie(t *testing.T, opts ...auth.CookieOption) (*auth.SessionCookie, auth.SessionStore) {
	t.Helper()
	store := auth.MemorySessions()
	c, err := auth.NewSessionCookie(store, secret, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c, store
}

func TestSessionCookieLoginAuthenticateLogout(t *testing.T) {
	c, store := newCookie(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/login", nil)
	if err := c.Login(rec, req, "user-7", map[string]string{"role": "admin"}); err != nil {
		t.Fatal(err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies = %v", cookies)
	}
	ck := cookies[0]
	if !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/" {
		t.Fatalf("cookie attrs = %+v", ck)
	}

	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(ck)
	if sub, err := c.Authenticate(r); err != nil || sub != "user-7" {
		t.Fatalf("%q %v", sub, err)
	}

	out := httptest.NewRecorder()
	if err := c.Logout(out, r); err != nil {
		t.Fatal(err)
	}
	cleared := out.Result().Cookies()[0]
	if cleared.MaxAge >= 0 || cleared.Value != "" {
		t.Fatalf("not cleared: %+v", cleared)
	}
	if _, err := c.Authenticate(r); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("session survived logout: %v", err)
	}
	_ = store
}

func TestSessionCookieRejectsForgeries(t *testing.T) {
	c, store := newCookie(t)
	_ = store.Save(context.Background(), auth.Session{ID: "abc", Subject: "victim"})
	other, _ := auth.NewSessionCookie(store, []byte("ffffffffffffffffffffffffffffffff"))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	_ = other.Login(rec, req, "attacker", nil)
	foreign := rec.Result().Cookies()[0]

	for name, value := range map[string]string{
		"unsigned":       "abc",
		"bad signature":  "abc.AAAA",
		"foreign secret": foreign.Value,
		"empty":          "",
		"dot only":       ".",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: "fletch_session", Value: value})
		if _, err := c.Authenticate(r); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := c.Authenticate(httptest.NewRequest("GET", "/", nil)); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("no cookie: %v", err)
	}
}

func TestSessionCookieExpiry(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	store := auth.MemorySessions(auth.WithClock(clock))
	c, _ := auth.NewSessionCookie(store, secret, auth.WithTTL(time.Hour), auth.WithCookieClock(clock))
	rec := httptest.NewRecorder()
	_ = c.Login(rec, httptest.NewRequest("GET", "/", nil), "u", nil)
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(rec.Result().Cookies()[0])
	if _, err := c.Authenticate(r); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(time.Hour)
	mu.Unlock()
	if _, err := c.Authenticate(r); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionCookieOptionsAndValidation(t *testing.T) {
	c, _ := newCookie(t, auth.WithSecure(false), auth.WithCookieName("sid"), auth.WithPath("/app"))
	rec := httptest.NewRecorder()
	_ = c.Login(rec, httptest.NewRequest("GET", "/", nil), "u", nil)
	ck := rec.Result().Cookies()[0]
	if ck.Secure || ck.Name != "sid" || ck.Path != "/app" || !ck.HttpOnly {
		t.Fatalf("cookie = %+v", ck)
	}
	if _, err := auth.NewSessionCookie(auth.MemorySessions(), []byte("short")); err == nil {
		t.Fatal("short secret accepted")
	}
	if _, err := auth.NewSessionCookie(nil, secret); err == nil {
		t.Fatal("nil store accepted")
	}
	d := c.Describe()
	for _, v := range d.Settings {
		if strings.Contains(v, string(secret)) {
			t.Fatal("secret leaked")
		}
	}
	if d.Settings["secret"] != auth.Redacted {
		t.Fatalf("describe = %+v", d)
	}
}

type failingAuth struct{}

func (failingAuth) Authenticate(*http.Request) (string, error) { return "", errors.New("db down") }
func (failingAuth) Describe() auth.Description                 { return auth.Description{Provider: "x"} }

func TestSessionMiddleware(t *testing.T) {
	c, _ := newCookie(t)
	rec := httptest.NewRecorder()
	_ = c.Login(rec, httptest.NewRequest("GET", "/", nil), "user-9", nil)
	ck := rec.Result().Cookies()[0]

	var seen string
	var has bool
	h := auth.SessionMiddleware(c)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, has = auth.User(r.Context())
	}))
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(ck)
	h.ServeHTTP(httptest.NewRecorder(), r)
	if !has || seen != "user-9" {
		t.Fatalf("user = %q %v", seen, has)
	}
	seen, has = "", false
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if has {
		t.Fatal("anonymous request got a user")
	}

	guarded := auth.SessionMiddleware(c)(auth.RequireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
	})))
	w := httptest.NewRecorder()
	guarded.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 401 {
		t.Fatalf("anonymous code = %d", w.Code)
	}
	w = httptest.NewRecorder()
	r = httptest.NewRequest("GET", "/", nil)
	r.AddCookie(ck)
	guarded.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("authed code = %d", w.Code)
	}
	w = httptest.NewRecorder()
	auth.SessionMiddleware(failingAuth{})(http.NotFoundHandler()).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 500 {
		t.Fatalf("backend failure code = %d", w.Code)
	}
}

func TestOriginProtection(t *testing.T) {
	mw, err := auth.OriginProtection("https://trusted.example.com")
	if err != nil {
		t.Fatal(err)
	}
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	do := func(method, origin, site string) int {
		r := httptest.NewRequest(method, "https://app.example.com/x", strings.NewReader(url.Values{}.Encode()))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := do("POST", "https://evil.example.com", "cross-site"); c != 403 {
		t.Errorf("cross-site POST = %d", c)
	}
	if c := do("POST", "https://app.example.com", "same-origin"); c != 204 {
		t.Errorf("same-origin POST = %d", c)
	}
	if c := do("POST", "https://trusted.example.com", "cross-site"); c != 204 {
		t.Errorf("trusted POST = %d", c)
	}
	if c := do("GET", "https://evil.example.com", "cross-site"); c != 204 {
		t.Errorf("safe method = %d", c)
	}
	if _, err := auth.OriginProtection("not a url"); err == nil {
		t.Error("bad trusted origin accepted")
	}
}
