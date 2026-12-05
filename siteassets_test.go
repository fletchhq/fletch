package fletch

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/crest"
)

func cssResolver(url string) assets.Resolver {
	return assets.NewFSResolver(fstest.MapFS{}, assets.Manifest{Entries: map[string]assets.Asset{
		"app.css": {Logical: "app.css", URL: url},
	}})
}

func assetEcho(w http.ResponseWriter, r *http.Request) {
	via := "none"
	if res, ok := assets.FromContext(r.Context()); ok {
		a, err := res.Resolve(r.Context(), "app.css")
		if err != nil {
			via = "error"
		} else {
			via = a.URL
		}
	}
	_, _ = w.Write([]byte(via + " " + crest.AssetURL(r.Context(), "app.css")))
}

func TestSiteAssetsPicksTheResolverByHost(t *testing.T) {
	app := New(WithAssets(cssResolver("/assets/app.default.css")))
	app.Use(SiteAssets(map[string]assets.Resolver{
		"Brand-A.test":  cssResolver("/assets/app.a.css"),
		"brand-b.test.": cssResolver("/assets/app.b.css"),
	}, cssResolver("/assets/app.fallback.css")))
	app.Router().Handle(http.MethodGet, "/", http.HandlerFunc(assetEcho))
	for _, c := range []struct{ host, want string }{
		{"brand-a.test", "/assets/app.a.css /assets/app.a.css"},
		{"BRAND-A.TEST:8443", "/assets/app.a.css /assets/app.a.css"},
		{"brand-b.test", "/assets/app.b.css /assets/app.b.css"},
		{"other.test", "/assets/app.fallback.css /assets/app.fallback.css"},
		{"bad_host!", "/assets/app.fallback.css /assets/app.fallback.css"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = c.host
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		if got := rec.Body.String(); got != c.want {
			t.Errorf("host %q: got %q, want %q", c.host, got, c.want)
		}
	}
}

func TestSiteAssetsWithoutFallbackKeepsTheAppResolver(t *testing.T) {
	app := New(WithAssets(cssResolver("/assets/app.default.css")))
	app.Use(SiteAssets(map[string]assets.Resolver{"brand-a.test": cssResolver("/assets/app.a.css")}, nil))
	app.Router().Handle(http.MethodGet, "/", http.HandlerFunc(assetEcho))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "other.test"
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if got, want := rec.Body.String(), "/assets/app.default.css /assets/app.default.css"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSiteAssetsOutsideAnApp(t *testing.T) {
	h := SiteAssets(map[string]assets.Resolver{"brand-a.test": cssResolver("/a.css")}, nil)(http.HandlerFunc(assetEcho))
	for _, c := range []struct{ host, want string }{
		{"brand-a.test", "/a.css /a.css"},
		{"brand-b.test", "none app.css"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = c.host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Body.String(); got != c.want {
			t.Errorf("host %q: got %q, want %q", c.host, got, c.want)
		}
	}
}

func TestSiteAssetsPanicsOnBadKeys(t *testing.T) {
	for name, m := range map[string]map[string]assets.Resolver{
		"invalid host": {"bad host": cssResolver("/a.css")},
		"nil resolver": {"a.test": nil},
		"duplicate":    {"a.test": cssResolver("/a.css"), "A.TEST": cssResolver("/b.css")},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				v := recover()
				if v == nil || !strings.HasPrefix(v.(string), "fletch: SiteAssets:") {
					t.Fatalf("recover() = %v, want a SiteAssets panic", v)
				}
			}()
			SiteAssets(m, nil)
		})
	}
}
