package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

func hostDiags(t *testing.T, src string) []ax.Diagnostic {
	t.Helper()
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{"bootstrap/app.go": src})
	tree, err := scanTree(".")
	if err != nil {
		t.Fatal(err)
	}
	return append(checkRoutes(tree), checkHosts(tree)...)
}

func diagCodes(diags []ax.Diagnostic) []string {
	out := []string{}
	for _, d := range diags {
		out = append(out, d.Code)
	}
	slices.Sort(out)
	return out
}

func wantCodes(t *testing.T, diags []ax.Diagnostic, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := diagCodes(diags); !slices.Equal(got, want) {
		t.Fatalf("codes = %v, want %v\n%+v", got, want, diags)
	}
}

const hostHeader = `package bootstrap

import (
	"net/http"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/router"
)

var (
	_ = fletch.New
	_ = domains.Normalize
	_ = live.New
	_ http.Handler
)

`

func TestCheckHostPatternW0800(t *testing.T) {
	bad := hostHeader + `
func routes(r *router.Router, h http.Handler) {
	r.Host("{site}.example.com").Handle(http.MethodGet, "/", h)
	r.Host("{tenant}.example.com").Handle(http.MethodGet, "/", h)
	r.Host("shop.*.com").Handle(http.MethodGet, "/", h)
	r.Host("{id}.api.example.com").Handle(http.MethodGet, "/u/{id}", h)
}
`
	diags := hostDiags(t, bad)
	wantCodes(t, diags, "W0800", "W0800", "W0800")
	for _, d := range diags {
		if d.Severity != ax.SeverityError || d.Hint == "" || d.Line == 0 {
			t.Errorf("diagnostic = %+v", d)
		}
	}
	msgs := diags[0].Message + "\n" + diags[1].Message + "\n" + diags[2].Message
	for _, want := range []string{"ambiguous", "wildcard", "also a parameter of host"} {
		if !strings.Contains(msgs, want) {
			t.Errorf("messages lack %q: %v", want, msgs)
		}
	}

	good := hostHeader + `
func routes(r *router.Router, h http.Handler) {
	r.Host("{site}.example.com").Handle(http.MethodGet, "/", h)
	r.Host("{site}.example.com").Handle(http.MethodGet, "/u/{id}", h)
	r.Host("{site}.{region}.example.com").Handle(http.MethodGet, "/", h)
	r.Host("admin.example.com").Handle(http.MethodGet, "/", h)
	r.Host("*").Handle(http.MethodGet, "/", h)
}
`
	wantCodes(t, hostDiags(t, good))
}

func TestCheckHostPatternSameRouteOnTwoHostsIsNotADuplicate(t *testing.T) {
	src := hostHeader + `
func routes(r *router.Router, h http.Handler) {
	r.Host("a.example.com").Handle(http.MethodGet, "/", h)
	r.Host("b.example.com").Handle(http.MethodGet, "/", h)
	r.Host("a.example.com").Handle(http.MethodGet, "/", h)
}
`
	diags := hostDiags(t, src)
	wantCodes(t, diags, "W0102")
	if !strings.Contains(diags[0].Message, "a.example.com") {
		t.Errorf("message = %s", diags[0].Message)
	}
}

func TestCheckHostLeakW0801(t *testing.T) {
	bad := hostHeader + `
func routes(r *router.Router, h http.Handler) {
	r.Handle(http.MethodGet, "/", h)
	r.Handle(http.MethodGet, "/healthz", h)
	r.Handle(http.MethodGet, "/assets/app.css", h)
	r.Host("admin.example.com").Handle(http.MethodGet, "/", h)
}
`
	diags := hostDiags(t, bad)
	wantCodes(t, diags, "W0801")
	if diags[0].Severity != ax.SeverityWarning || !strings.Contains(diags[0].Message, "GET /") {
		t.Errorf("diagnostic = %+v", diags[0])
	}

	infraOnly := hostHeader + `
func routes(r *router.Router, h http.Handler) {
	r.Handle(http.MethodGet, "/healthz", h)
	r.Handle(http.MethodGet, "/readyz", h)
	r.Handle(http.MethodGet, "/metrics", h)
	r.Handle(http.MethodGet, "/assets/app.css", h)
	r.Handle(http.MethodGet, "/_fletch/live", h)
	r.Host("admin.example.com").Handle(http.MethodGet, "/", h)
}
`
	wantCodes(t, hostDiags(t, infraOnly))

	strict := hostHeader + `
var _ = router.WithHostFallthrough(false)

func routes(r *router.Router, h http.Handler) {
	r.Handle(http.MethodGet, "/", h)
	r.Host("admin.example.com").Handle(http.MethodGet, "/", h)
}
`
	wantCodes(t, hostDiags(t, strict))

	noHosts := hostHeader + `
func routes(r *router.Router, h http.Handler) {
	r.Handle(http.MethodGet, "/", h)
}
`
	wantCodes(t, hostDiags(t, noHosts))

	viaGroup := hostHeader + `
func routes(r *router.Router, h http.Handler) {
	site := r.Host("{site}.example.com")
	api := site.Group("/api")
	api.Handle(http.MethodGet, "/items", h)
}
`
	wantCodes(t, hostDiags(t, viaGroup))
}

func TestCheckHostAskInsideGroupW0802(t *testing.T) {
	bad := hostHeader + `
func routes(r *router.Router, h http.Handler, res *domains.Resolver) {
	r.Host("platform.example.com").Handle(http.MethodGet, "/_fletch/tls/ask", h)
	r.Host("*").Mount("/ask", domains.AskHandler(res, domains.WithAskToken("t")))
	grp := r.Host("admin.example.com").Group("/_fletch/tls")
	grp.Handle(http.MethodGet, "/ask", h)
}
`
	diags := hostDiags(t, bad)
	wantCodes(t, diags, "W0802", "W0802", "W0802")
	if diags[0].Severity != ax.SeverityError || !strings.Contains(diags[0].Message, "Host(") {
		t.Errorf("diagnostic = %+v", diags[0])
	}

	good := hostHeader + `
func routes(r *router.Router, h http.Handler, res *domains.Resolver) {
	r.Handle(http.MethodGet, "/_fletch/tls/ask", domains.AskHandler(res, domains.WithAskToken("t")))
	r.Host("platform.example.com").Handle(http.MethodGet, "/", h)
}
`
	wantCodes(t, hostDiags(t, good))
}

func TestCheckAskHandlerGuardW0803(t *testing.T) {
	bad := hostHeader + `
func ask(res *domains.Resolver) []http.Handler {
	return []http.Handler{
		domains.AskHandler(res),
		domains.AskHandler(res, domains.WithSomethingElse()),
		domains.AskHandler(res, domains.WithAllowHost(func(string) bool { return true })),
		domains.AskHandler(res, domains.WithInsecureNoGuard()),
	}
}
`
	diags := hostDiags(t, bad)
	wantCodes(t, diags, "W0803", "W0803", "W0803", "W0803")
	if diags[0].Severity != ax.SeverityError || diags[0].Hint == "" {
		t.Errorf("diagnostic = %+v", diags[0])
	}

	good := hostHeader + `
var opts []domains.AskOption

func ask(res *domains.Resolver, o domains.AskOption) []http.Handler {
	return []http.Handler{
		domains.AskHandler(res, domains.WithAskToken("t")),
		domains.AskHandler(res, domains.WithAskPeers("127.0.0.1/32")),
		domains.AskHandler(res, domains.WithAskPeers("10.0.0.0/8"), domains.WithAllowHost(nil)),
		domains.AskHandler(res, opts...),
		domains.AskHandler(res, o),
	}
}
`
	wantCodes(t, hostDiags(t, good))
}

func TestCheckAskHandlerGuardIgnoresTestFilesAndOtherPackages(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"bootstrap/ask_test.go": "package bootstrap\n\nimport \"github.com/fletchhq/fletch/domains\"\n\nvar _ = domains.AskHandler(nil)\n",
		"bootstrap/other.go":    "package bootstrap\n\nimport domains \"example.com/other/domains\"\n\nvar _ = domains.AskHandler(nil)\n",
	})
	tree, err := scanTree(".")
	if err != nil {
		t.Fatal(err)
	}
	wantCodes(t, checkHosts(tree))
}

func TestCheckLiveHostBindingW0804(t *testing.T) {
	bad := hostHeader + `
func routes(r *router.Router, h http.Handler, view func() live.Component) {
	site := r.Host("{site}.example.com")
	site.Handle(http.MethodGet, "/", h)
	fletch.MountLive(site, "board", "/board", view)
	fletch.MountLive(site, "other", "/other", view, live.WithMailbox(4))
	_ = live.New(view)
	_ = fletch.Live(view)
}
`
	diags := hostDiags(t, bad)
	wantCodes(t, diags, "W0804", "W0804", "W0804", "W0804")
	if diags[0].Severity != ax.SeverityWarning || !strings.Contains(diags[0].Hint, "WithHostBinding") {
		t.Errorf("diagnostic = %+v", diags[0])
	}

	good := hostHeader + `
func routes(r *router.Router, h http.Handler, view func() live.Component) {
	site := r.Host("{site}.example.com")
	site.Handle(http.MethodGet, "/", h)
	fletch.MountLive(site, "board", "/board", view, live.WithHostBinding())
	_ = live.New(view, live.WithMailbox(4), live.WithHostBinding())
	_ = fletch.Live(view, live.WithHostBinding())
}
`
	wantCodes(t, hostDiags(t, good))

	noHosts := hostHeader + `
func routes(r *router.Router, view func() live.Component) {
	fletch.MountLive(r, "board", "/board", view)
}
`
	wantCodes(t, hostDiags(t, noHosts))
}

func TestCheckHostNonLiteralHostIsNotADuplicate(t *testing.T) {
	src := hostHeader + `
type hostCfg struct{ A, B string }

func routes(r *router.Router, h http.Handler, cfg hostCfg) {
	r.Host(cfg.A).Handle(http.MethodGet, "/", h)
	r.Host(cfg.B).Handle(http.MethodGet, "/", h)
}
`
	for _, d := range hostDiags(t, src) {
		if d.Code == "W0102" {
			t.Fatalf("false duplicate: %+v", d)
		}
	}
}
