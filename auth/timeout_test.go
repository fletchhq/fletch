package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type revocations struct {
	mu   sync.Mutex
	keys []string
}

func (r *revocations) add(k string) {
	r.mu.Lock()
	r.keys = append(r.keys, k)
	r.mu.Unlock()
}

func (r *revocations) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.keys)
}

func loginReq(t *testing.T, c *auth.SessionCookie, subject string) *http.Request {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := c.Login(rec, httptest.NewRequest("POST", "/login", nil), subject, nil); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(rec.Result().Cookies()[0])
	return r
}

func TestIdleTimeoutSlidesUpToAbsoluteCap(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	var rev revocations
	store := auth.MemorySessions(auth.WithClock(clk.now))
	c, err := auth.NewSessionCookie(store, secret, auth.WithCookieClock(clk.now),
		auth.WithIdleTimeout(10*time.Minute), auth.WithAbsoluteTimeout(time.Hour), auth.WithOnSessionRevoked(rev.add))
	if err != nil {
		t.Fatal(err)
	}
	r := loginReq(t, c, "nurse-1")
	sess, err := c.AuthenticateSession(r)
	if err != nil || !sess.AuthTime.Equal(clk.now()) || !sess.ExpiresAt.Equal(clk.now().Add(10*time.Minute)) {
		t.Fatalf("fresh session = %+v, %v", sess, err)
	}
	for i := range 5 {
		clk.add(9 * time.Minute)
		if _, err := c.Authenticate(r); err != nil {
			t.Fatalf("active use %d at +%v: %v", i, time.Duration(i+1)*9*time.Minute, err)
		}
	}
	clk.add(9 * time.Minute) // +54m: still inside the cap, expiry now clamps to it
	sess, err = c.AuthenticateSession(r)
	if err != nil || !sess.ExpiresAt.Equal(sess.AuthTime.Add(time.Hour)) {
		t.Fatalf("near cap: %+v, %v", sess, err)
	}
	clk.add(6 * time.Minute) // +60m
	if _, err := c.Authenticate(r); err != auth.ErrUnauthenticated {
		t.Fatalf("at the absolute cap err = %v, want ErrUnauthenticated", err)
	}
	if got := rev.list(); len(got) != 0 {
		t.Fatalf("expiry reported as revocation: %v", got)
	}

	r = loginReq(t, c, "nurse-1")
	clk.add(11 * time.Minute)
	if _, err := c.Authenticate(r); err != auth.ErrUnauthenticated {
		t.Fatalf("idle 11m err = %v, want ErrUnauthenticated", err)
	}
}

func TestRevocationCallbacks(t *testing.T) {
	var rev revocations
	c, _ := newCookie(t, auth.WithOnSessionRevoked(rev.add))
	a := loginReq(t, c, "u1")
	b := loginReq(t, c, "u1")
	other := loginReq(t, c, "u2")
	if err := c.RevokeUser(context.Background(), "u1"); err != nil {
		t.Fatal(err)
	}
	got := rev.list()
	slices.Sort(got)
	want := []string{c.BindingKey(a), c.BindingKey(b)}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("revoked = %v, want %v", got, want)
	}
	for _, r := range []*http.Request{a, b} {
		if _, err := c.Authenticate(r); err != auth.ErrUnauthenticated {
			t.Fatalf("revoked session still authenticates: %v", err)
		}
	}
	if err := c.Logout(httptest.NewRecorder(), other); err != nil {
		t.Fatal(err)
	}
	if got := rev.list(); len(got) != 3 || got[2] != c.BindingKey(other) {
		t.Fatalf("logout revoked = %v", got)
	}
	if c.BindingKey(httptest.NewRequest("GET", "/", nil)) != "" {
		t.Fatal("BindingKey without a cookie")
	}
}

func TestLoginSessionKeepsAuthTimeAndAMR(t *testing.T) {
	c, _ := newCookie(t)
	rec := httptest.NewRecorder()
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	if err := c.LoginSession(rec, httptest.NewRequest("POST", "/", nil), auth.Session{Subject: "u", AuthTime: at, AMR: []string{"pwd", "mfa"}}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(rec.Result().Cookies()[0])
	sess, err := c.AuthenticateSession(r)
	if err != nil || !sess.AuthTime.Equal(at) || !slices.Equal(sess.AMR, []string{"pwd", "mfa"}) {
		t.Fatalf("session = %+v, %v", sess, err)
	}
}
