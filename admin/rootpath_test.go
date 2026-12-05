package admin_test

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/admin"
)

// urlValues finds the URLs of a page or a Live frame: link, script, and
// form attributes, data-*-url attributes, and JSON "url" values.
var urlValues = regexp.MustCompile(`(?:href|src|action|formaction|data-[a-z-]*url)=\\?"([^"\\]*)|"url":\s*"([^"]*)"`)

func noDoubleSlash(t *testing.T, what, s string) {
	t.Helper()
	n := 0
	for _, m := range urlValues.FindAllStringSubmatch(s, -1) {
		u := m[1] + m[2]
		n++
		if _, rest, ok := strings.Cut(u, "://"); ok {
			u = rest
		}
		if strings.Contains(u, "//") {
			t.Errorf("%s has a URL with //: %q", what, m[1]+m[2])
		}
	}
	if n == 0 && strings.Contains(s, "<html") {
		t.Errorf("%s: no URLs found to check", what)
	}
}

func TestRootPathPanelBuildsSingleSlashURLs(t *testing.T) {
	w := newWorld(t, admin.WithPath("/"))
	if got := w.panel.Path(); got != "/" {
		t.Fatalf("Path() = %q", got)
	}
	if got, want := w.panel.MountPrefixes(), []string{"/", "/_assets", "/_search", "/_upload", "/pages", "/orders", "/widgets"}; !slices.Equal(got, want) {
		t.Fatalf("MountPrefixes() = %v, want %v", got, want)
	}
	ada, otto := w.c.As("ada"), w.c.As("otto")

	home := ada.Get("/")
	wantStatus(t, home.Status, http.StatusOK, home.Body)
	noDoubleSlash(t, "GET /", home.Body)
	for _, want := range []string{`href="/"`, `href="/orders"`, `href="/widgets"`, `href="/_assets/`} {
		if !strings.Contains(home.Body, want) {
			t.Errorf("GET / lacks %s", want)
		}
	}
	for _, c := range home.Header.Values("Set-Cookie") {
		if strings.HasPrefix(c, "fletch_csrf=") && !strings.Contains(c, "Path=/;") && !strings.HasSuffix(c, "Path=/") {
			t.Errorf("CSRF cookie path: %s", c)
		}
	}
	if ada.CSRFToken("/orders/ord_100") == "" {
		t.Error("the CSRF cookie set at / does not reach resource paths")
	}
	css := regexp.MustCompile(`href="(/_assets/[^"]+\.css)"`).FindStringSubmatch(home.Body)
	if css == nil {
		t.Fatal("no stylesheet under /_assets/")
	}
	if res := ada.Get(css[1]); res.Status != http.StatusOK {
		t.Errorf("GET %s = %d", css[1], res.Status)
	}

	for _, path := range []string{"/orders", "/orders?sort=-total&page=2&per=5", "/orders/ord_100", "/widgets", "/widgets/1", "/widgets/1/edit", "/widgets/new"} {
		res := ada.Get(path)
		wantStatus(t, res.Status, http.StatusOK, res.Body)
		noDoubleSlash(t, "GET "+path, res.Body)
	}
	detail := ada.Get("/widgets/1").Body
	for _, want := range []string{`href="/widgets/1/edit"`, `action="/widgets/1/delete"`, `href="/widgets"`} {
		if !strings.Contains(detail, want) {
			t.Errorf("widget detail lacks %s", want)
		}
	}
	if res := ada.Get("/nope"); res.Status != http.StatusNotFound {
		t.Errorf("GET /nope = %d", res.Status)
	}

	l := otto.Live("/orders")
	f := l.Push("index.search", map[string]any{"q": "buyer2"})
	if url := string(f.Events["admin:url"]); !strings.Contains(url, `"/orders?q=buyer2"`) {
		t.Errorf("search url event = %s", url)
	}
	noDoubleSlash(t, "index frame", f.Raw)

	f = otto.Live("/widgets/1/edit").Push("form.save", map[string]any{"name": "Anchor XL", "sku": "ANC-1", "price_cents": "12.50", "kind": "bolt", "variant": "m4", "tags": []string{"steel"}})
	if f.Redirect != "/widgets/1?n=updated" {
		t.Fatalf("edit save: %+v", f)
	}
	f = otto.Live("/widgets/new").Push("form.save", map[string]any{"name": "Bracket", "price_cents": "3", "kind": "nut", "variant": "wing"})
	if f.Redirect != "/widgets/2?n=created" {
		t.Fatalf("create: %+v", f)
	}

	res := otto.Post("/orders/ord_100/actions/refund", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if loc := res.Header.Get("Location"); !strings.HasPrefix(loc, "/orders/ord_100?flash=") {
		t.Errorf("action redirect = %q", loc)
	}
	res = otto.Post("/widgets/2/delete", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if loc := res.Header.Get("Location"); loc != "/widgets?n=deleted" {
		t.Errorf("delete redirect = %q", loc)
	}
	if _, ok := w.store.widgets[2]; ok {
		t.Error("delete kept the row")
	}
	if res := otto.PostRaw("/widgets/1/delete", nil); res.Status != http.StatusForbidden {
		t.Errorf("delete without CSRF at / = %d", res.Status)
	}
}

func TestWithPathRejectsUncleanPaths(t *testing.T) {
	for _, path := range []string{"/a//b", "/a b", "/a?b", "/a%2fb"} {
		p := admin.New("admin", admin.WithPath(path))
		if err := p.Adopt(nil); err == nil || !strings.Contains(err.Error(), "is not a clean path") {
			t.Errorf("WithPath(%q): %v", path, err)
		}
	}
	for path, want := range map[string]string{"/": "/", "": "/", "//": "/", "/ops/": "/ops"} {
		if got := admin.New("admin", admin.WithPath(path)).Path(); got != want {
			t.Errorf("WithPath(%q).Path() = %q, want %q", path, got, want)
		}
	}
}
