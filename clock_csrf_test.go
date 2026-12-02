package fletch

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
	csrfrt "github.com/fletchhq/fletch/elements/csrf/rt"
	"github.com/fletchhq/fletch/router"
)

func TestWithClockIsSharedByDefaultSessionsAndCookie(t *testing.T) {
	now := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	app := New(WithClock(func() time.Time { return now }))
	if app.Clock()().Year() != 2020 {
		t.Fatal("Clock ignores WithClock")
	}
	c, err := app.SessionCookie([]byte("0123456789abcdef0123456789abcdef"), auth.WithTTL(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := c.Login(rec, httptest.NewRequest("POST", "/login", nil), "u1", nil); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(rec.Result().Cookies()[0])
	if sub, err := c.Authenticate(r); err != nil || sub != "u1" {
		t.Fatalf("a test clock far behind the wall clock signed the user out: %q %v", sub, err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := c.Authenticate(r); err == nil {
		t.Fatal("session outlived its ttl on the app clock")
	}
}

func TestDefaultClockIsWallClock(t *testing.T) {
	app := New()
	if d := time.Since(app.Clock()()); d < 0 || d > time.Minute {
		t.Fatalf("clock is %v behind", d)
	}
	if _, ok := app.Sessions().(auth.UserSessionStore); !ok {
		t.Fatal("default sessions cannot be listed by user")
	}
}

func TestCSRFFeedsTheElementRuntime(t *testing.T) {
	mw, err := CSRF([]byte("0123456789abcdef0123456789abcdef"), auth.WithCSRFSecure(false))
	if err != nil {
		t.Fatal(err)
	}
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := csrfrt.Field("_csrf").Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/form", nil))
	ck := rec.Result().Cookies()[0]
	body := rec.Body.String()
	if !strings.HasPrefix(body, `<input type="hidden" name="_csrf" value="`) || !strings.Contains(ck.Value, strings.Split(body, `"`)[5]) {
		t.Fatalf("body %q, cookie %q", body, ck.Value)
	}
	token := strings.Split(body, `"`)[5]

	post := func(tok string) int {
		r := httptest.NewRequest("POST", "/form", strings.NewReader(url.Values{"_csrf": {tok}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(ck)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if post(token) != http.StatusNoContent || post("bad") != http.StatusForbidden {
		t.Fatal("token not enforced")
	}
}

type csrfNoteIn struct {
	router.Public
	Body string `form:"body"`
}

func (in *csrfNoteIn) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }

func TestRouterCSRFKeepsTheFormBodyLimit(t *testing.T) {
	mw, err := CSRF([]byte("0123456789abcdef0123456789abcdef"), auth.WithCSRFSecure(false))
	if err != nil {
		t.Fatal(err)
	}
	r := router.New()
	r.Use(mw)
	r.Handle(http.MethodGet, "/note", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, csrfrt.Token(r.Context()))
	}))
	var saved int
	router.PostForm(r, "", "/note", func(c *router.Ctx, in *csrfNoteIn) (*router.PageResult, error) {
		saved = len(in.Body)
		return router.SeeOther("/note"), nil
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/note", nil))
	ck, tok := rec.Result().Cookies()[0], rec.Body.String()

	post := func(body string) int {
		req := httptest.NewRequest("POST", "/note", strings.NewReader(url.Values{"_csrf": {tok}, "body": {body}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(ck)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if got := post("hi"); got != http.StatusSeeOther || saved != 2 {
		t.Fatalf("small form: %d, saved %d", got, saved)
	}
	saved = 0
	if got := post(strings.Repeat("x", 2<<20)); got != http.StatusRequestEntityTooLarge || saved != 0 {
		t.Fatalf("oversized form on a CSRF route: %d, saved %d", got, saved)
	}
}

func TestRouterCSRFRaisedLimitKeepsDeleteFormLimit(t *testing.T) {
	mw, err := CSRF([]byte("0123456789abcdef0123456789abcdef"), auth.WithCSRFSecure(false), auth.WithCSRFMaxBodyBytes(2<<20))
	if err != nil {
		t.Fatal(err)
	}
	r := router.New()
	r.Use(mw)
	r.Handle(http.MethodGet, "/note", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, csrfrt.Token(r.Context()))
	}))
	var saved int
	router.DeleteForm(r, "", "/note", func(c *router.Ctx, in *csrfNoteIn) (*router.PageResult, error) {
		saved = len(in.Body)
		return router.SeeOther("/note"), nil
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/note", nil))
	ck, tok := rec.Result().Cookies()[0], rec.Body.String()

	del := func(body string) int {
		req := httptest.NewRequest("DELETE", "/note", strings.NewReader(url.Values{"_csrf": {tok}, "body": {body}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(ck)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if got := del("hi"); got != http.StatusSeeOther || saved != 2 {
		t.Fatalf("small DELETE form: %d, saved %d", got, saved)
	}
	saved = 0
	got := del(strings.Repeat("x", 3<<19))
	if (got != http.StatusRequestEntityTooLarge && got != http.StatusBadRequest) || saved != 0 {
		t.Fatalf("1.5 MiB DELETE form under a 2 MiB CSRF limit: %d, saved %d", got, saved)
	}
}
