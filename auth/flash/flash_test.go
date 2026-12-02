package flash_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth/flash"
)

var secret = []byte("0123456789abcdef0123456789abcdef")

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(t *testing.T, opts ...flash.Option) (*flash.Flash, *clock) {
	t.Helper()
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	f, err := flash.New(secret, append([]flash.Option{flash.WithClock(clk.now)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return f, clk
}

func request(ck *http.Cookie) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	if ck != nil {
		r.AddCookie(ck)
	}
	return r
}

func TestSetPop(t *testing.T) {
	f, _ := setup(t)
	rec := httptest.NewRecorder()
	if err := f.SetMessages(rec, flash.Message{Kind: "success", Text: "Saved <b>"}, flash.Message{Kind: "info", Text: "two"}); err != nil {
		t.Fatal(err)
	}
	ck := rec.Result().Cookies()[0]
	if !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteLaxMode || ck.MaxAge != 300 {
		t.Fatalf("cookie = %+v", ck)
	}
	out := httptest.NewRecorder()
	msgs, ok := f.Pop(out, request(ck))
	if !ok || len(msgs) != 2 || msgs[0] != (flash.Message{Kind: "success", Text: "Saved <b>"}) || msgs[1].Text != "two" {
		t.Fatalf("msgs = %+v %v", msgs, ok)
	}
	cleared := out.Result().Cookies()[0]
	if cleared.MaxAge >= 0 || cleared.Value != "" {
		t.Fatalf("not cleared: %+v", cleared)
	}
	if msgs, ok := f.Pop(httptest.NewRecorder(), request(nil)); ok || msgs != nil {
		t.Fatal("messages without cookie")
	}
}

func TestSingleSet(t *testing.T) {
	f, _ := setup(t)
	rec := httptest.NewRecorder()
	if err := f.Set(rec, "error", "bad"); err != nil {
		t.Fatal(err)
	}
	msgs, ok := f.Pop(httptest.NewRecorder(), request(rec.Result().Cookies()[0]))
	if !ok || len(msgs) != 1 || msgs[0].Kind != "error" {
		t.Fatalf("%+v", msgs)
	}
}

func TestExpiry(t *testing.T) {
	f, clk := setup(t, flash.WithMaxAge(time.Minute))
	rec := httptest.NewRecorder()
	_ = f.Set(rec, "info", "x")
	ck := rec.Result().Cookies()[0]
	clk.t = clk.t.Add(59 * time.Second)
	if _, ok := f.Pop(httptest.NewRecorder(), request(ck)); !ok {
		t.Fatal("expired early")
	}
	clk.t = clk.t.Add(time.Second)
	out := httptest.NewRecorder()
	if _, ok := f.Pop(out, request(ck)); ok {
		t.Fatal("expired message returned")
	}
	if len(out.Result().Cookies()) != 1 {
		t.Fatal("expired cookie not cleared")
	}
}

func TestForgeryRejected(t *testing.T) {
	f, _ := setup(t)
	other, _ := flash.New([]byte("ffffffffffffffffffffffffffffffff"))
	rec := httptest.NewRecorder()
	_ = other.Set(rec, "info", "x")
	foreign := rec.Result().Cookies()[0]

	good := httptest.NewRecorder()
	_ = f.Set(good, "info", "x")
	ck := good.Result().Cookies()[0]
	tampered := *ck
	tampered.Value = "X" + ck.Value[1:]

	for name, c := range map[string]*http.Cookie{
		"other secret": foreign, "tampered": &tampered,
		"no dot": {Name: "fletch_flash", Value: "abc"}, "garbage": {Name: "fletch_flash", Value: "a.b"},
	} {
		if _, ok := f.Pop(httptest.NewRecorder(), request(c)); ok {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestOptionsAndLimits(t *testing.T) {
	if _, err := flash.New([]byte("short")); err == nil {
		t.Fatal("short secret accepted")
	}
	f, _ := setup(t, flash.WithCookieName("fl"), flash.WithPath("/app"), flash.WithSecure(false))
	rec := httptest.NewRecorder()
	_ = f.Set(rec, "info", "x")
	ck := rec.Result().Cookies()[0]
	if ck.Name != "fl" || ck.Path != "/app" || ck.Secure {
		t.Fatalf("%+v", ck)
	}
	if err := f.Set(httptest.NewRecorder(), "info", strings.Repeat("x", 5000)); err != flash.ErrTooLarge {
		t.Fatalf("err = %v", err)
	}
}
