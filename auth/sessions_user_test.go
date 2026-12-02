package auth_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fletchhq/fletch/auth"
)

func TestSessionCookieSessionAndMiddleware(t *testing.T) {
	c, store := newCookie(t)
	rec := httptest.NewRecorder()
	if err := c.Login(rec, httptest.NewRequest("POST", "/login", nil), "user-7", map[string]string{"ua": "curl"}); err != nil {
		t.Fatal(err)
	}
	ck := rec.Result().Cookies()[0]

	r := httptest.NewRequest("GET", "/", nil)
	if _, ok := c.Session(r); ok {
		t.Fatal("session without cookie")
	}
	r.AddCookie(ck)
	sess, ok := c.Session(r)
	if !ok || sess.Subject != "user-7" || sess.Data["ua"] != "curl" || sess.ID == "" {
		t.Fatalf("session = %+v %v", sess, ok)
	}
	if list, _ := store.(auth.UserSessionStore).ListByUser(r.Context(), "user-7"); len(list) != 1 || list[0].ID != sess.ID {
		t.Fatalf("list = %+v", list)
	}

	var fromCtx auth.Session
	var found bool
	h := auth.SessionMiddleware(c)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fromCtx, found = auth.SessionFromContext(r.Context())
	}))
	h.ServeHTTP(httptest.NewRecorder(), r)
	if !found || fromCtx.ID != sess.ID {
		t.Fatalf("ctx session = %+v %v", fromCtx, found)
	}

	if err := store.(auth.UserSessionStore).DeleteByUser(r.Context(), "user-7"); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Session(r); ok {
		t.Fatal("session survived DeleteByUser")
	}
}
