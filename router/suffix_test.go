package router

import (
	"fmt"
	"testing"
)

type pixelIn struct {
	Public
	Token string `path:"token"`
	ID    int64  `path:"id"`
}

func (in *pixelIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestTypedRoutesWithSuffixAndConstraint(t *testing.T) {
	r := New()
	page := func(c *Ctx, in *pixelIn) (*PageResult, error) {
		return Page(html(fmt.Sprintf("%s:%d", in.Token, in.ID))), nil
	}
	GetPage(r, "pixel", "/rt/{id:[0-9]+}/o/{token}.gif", page)
	GetPage(r, "pixel.slug", "/rt/{token:[a-z-]+}/o/{id:[0-9]+}.json", page)

	for path, want := range map[string]string{
		"/rt/12/o/abc.gif":       "200 abc:12",
		"/rt/promo-a/o/7.json":   "200 promo-a:7",
		"/rt/x1/o/abc.gif":       "404 ",
		"/rt/12/o/abc.png":       "404 ",
		"/rt/promo/o/seven.json": "404 ",
	} {
		rec := do(r, "GET", path)
		got := fmt.Sprintf("%d %s", rec.Code, rec.Body.String())
		if rec.Code == 404 {
			got = "404 "
		}
		if got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	if u, err := r.URL("pixel", "id", "12", "token", "abc"); err != nil || u != "/rt/12/o/abc.gif" {
		t.Fatalf("URL: %q %v", u, err)
	}
	if _, err := r.URL("pixel", "id", "x", "token", "abc"); err == nil {
		t.Fatal("URL must reject a value that breaks the constraint")
	}
}
