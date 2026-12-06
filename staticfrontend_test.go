package fletch_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/router"
)

var splitTpl = tpl([]slot.SlotKind{slot.Text}, `<button id="inc" data-f-click="h0">+</button><b id="n"><!--f0-->`, `<!--/f0--></b>`)

type splitView struct{ n int }

func (v *splitView) Mount(*live.Ctx) error { return nil }
func (v *splitView) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{
		Template: splitTpl,
		Dynamic:  map[int]any{0: strconv.Itoa(v.n)},
		Handlers: map[string]slot.Handler{"h0": func(context.Context) error { v.n++; return nil }},
	}
}

const site = "https://example.com"

func requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-User") == "" {
			http.Error(w, "login", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// splitApp is a backend with CSRF, two Live pages, one behind a group's
// auth middleware, and two form routes.
func splitApp(t *testing.T, sf *fletch.StaticFrontend) *fletch.App {
	t.Helper()
	csrf, err := fletch.CSRF([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	opts := []fletch.Option{fletch.WithAllowMemoryQueue(), fletch.WithRoutes(func(r *router.Router) {
		r.Use(csrf)
		view := func() live.Component { return &splitView{} }
		fletch.MountLive(r, "counter", "/counter", view)
		fletch.MountLive(r, "counter-sse", "/counter-sse", view, live.WithTransport(live.TransportSSE))
		fletch.MountLive(r.Group("/admin", requireAuth), "admin", "/board", view)
		ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "sent") })
		r.Handle(http.MethodPost, "/contact", ok)
		r.Handle(http.MethodPost, "/other", ok)
	})}
	if sf != nil {
		opts = append(opts, fletch.WithStaticFrontend(*sf))
	}
	return fletch.New(opts...)
}

func defaultFrontend() *fletch.StaticFrontend {
	return &fletch.StaticFrontend{Origins: []string{site, "https://*.preview.example.dev"}, Credentials: true, Forms: []string{"/contact"}}
}

func serveRec(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestStaticFrontendRoutes(t *testing.T) {
	app := splitApp(t, defaultFrontend())
	got := map[string]string{}
	for _, r := range app.Router().RouteTable() {
		if strings.HasPrefix(r.Path, fletch.LivePrefix) {
			got[r.Method+" "+r.Path] = r.Kind + " " + r.Name
		}
	}
	want := map[string]string{
		"GET /_fletch/live/counter":      "live-endpoint counter.live",
		"POST /_fletch/live/counter":     "live-endpoint ",
		"GET /_fletch/live/counter-sse":  "live-endpoint counter-sse.live",
		"POST /_fletch/live/counter-sse": "live-endpoint ",
		"GET /_fletch/live/admin/board":  "live-endpoint admin.live",
		"POST /_fletch/live/admin/board": "live-endpoint ",
	}
	if len(got) != len(want) {
		t.Fatalf("endpoints = %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if rec := serveRec(app.Handler(), httptest.NewRequest(http.MethodGet, "/_fletch/live/admin/board", nil)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("the endpoint skipped its group's middleware: %d", rec.Code)
	}
	var out bytes.Buffer
	if !app.HandleInspectFlag([]string{"--fletch-inspect"}, &out) {
		t.Fatal("inspect flag not handled")
	}
	for _, want := range []string{`"endpoint": "/_fletch/live/counter"`, `"static_frontend"`, `"origins": "https://example.com,https://*.preview.example.dev"`, `"cookies": "true"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("inspect missing %s", want)
		}
	}
	for _, r := range splitApp(t, nil).Router().RouteTable() {
		if strings.HasPrefix(r.Path, "/_fletch/live") || r.Path == fletch.ContractPath {
			t.Fatalf("endpoint without WithStaticFrontend: %+v", r)
		}
	}
}

func TestStaticFrontendContractCORS(t *testing.T) {
	app := splitApp(t, defaultFrontend())
	req := httptest.NewRequest(http.MethodGet, fletch.ContractPath, nil)
	req.Header.Set("Origin", site)
	rec := serveRec(app.Handler(), req)
	if rec.Code != 200 || rec.Header().Get("Access-Control-Allow-Origin") != site || rec.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("contract = %d %v", rec.Code, rec.Header())
	}
	var c fletch.Contract
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	if c.Proto != live.Protocol || c.Build == "" || c.Fletch != fletch.Version || !c.Credentials || strings.Join(c.Transports, ",") != "sse,ws" || len(c.Live) != 3 {
		t.Fatalf("contract = %+v", c)
	}
	if c.Live[0].Name != "counter" || c.Live[0].Path != "/counter" || c.Live[0].FP != splitTpl.Fingerprint {
		t.Fatalf("contract live[0] = %+v", c.Live[0])
	}

	req.Header.Set("Origin", "https://evil.example")
	if rec := serveRec(app.Handler(), req); rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("contract CORS for a foreign origin: %v", rec.Header())
	}

	pre := func(origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodOptions, "/_fletch/live/counter", nil)
		r.Header.Set("Origin", origin)
		r.Header.Set("Access-Control-Request-Method", "POST")
		r.Header.Set("Access-Control-Request-Headers", "content-type")
		return serveRec(app.Handler(), r)
	}
	if rec := pre(site); rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != site || rec.Header().Get("Access-Control-Allow-Credentials") != "true" || !strings.Contains(strings.ToLower(rec.Header().Get("Access-Control-Allow-Headers")), "content-type") {
		t.Fatalf("preflight = %d %v", rec.Code, rec.Header())
	}
	if rec := pre("https://evil-example.com"); rec.Code != http.StatusForbidden || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("foreign preflight = %d %v", rec.Code, rec.Header())
	}
}

func probeJoin(app *fletch.App, path string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"t":"join","probe":true,"v":2}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "text/event-stream")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return serveRec(app.Handler(), r)
}

func TestStaticFrontendOriginCSRF(t *testing.T) {
	app := splitApp(t, defaultFrontend())
	ok := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != 200 {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	refused := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s = %d %s, want 403", name, rec.Code, rec.Body)
		}
	}
	rec := probeJoin(app, "/_fletch/live/counter", map[string]string{"Origin": site})
	ok("allowed origin", rec)
	if !strings.Contains(rec.Body.String(), `"t":"probe"`) {
		t.Fatalf("probe body = %s", rec.Body)
	}
	ok("wildcard subdomain", probeJoin(app, "/_fletch/live/counter", map[string]string{"Origin": "https://pr-1.preview.example.dev"}))
	refused("no Origin", probeJoin(app, "/_fletch/live/counter", nil))
	refused("no Origin, cross-site fetch", probeJoin(app, "/_fletch/live/counter", map[string]string{"Sec-Fetch-Site": "cross-site"}))
	refused("null origin", probeJoin(app, "/_fletch/live/counter", map[string]string{"Origin": "null"}))
	refused("look-alike suffix", probeJoin(app, "/_fletch/live/counter", map[string]string{"Origin": "https://evil-example.com"}))
	refused("http instead of https", probeJoin(app, "/_fletch/live/counter", map[string]string{"Origin": "http://example.com"}))
	refused("bare wildcard domain", probeJoin(app, "/_fletch/live/counter", map[string]string{"Origin": "https://preview.example.dev"}))
	refused("allowed origin on the page path", probeJoin(app, "/counter", map[string]string{"Origin": site}))

	form := func(a *fletch.App, path, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("name=x"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		return serveRec(a.Handler(), r)
	}
	ok("Forms path", form(app, "/contact", site))
	refused("Forms path from a foreign origin", form(app, "/contact", "https://evil.example"))
	refused("path outside Forms", form(app, "/other", site))
	refused("without WithStaticFrontend", form(splitApp(t, nil), "/contact", site))
}

func TestStaticFrontendShellExport(t *testing.T) {
	app := splitApp(t, defaultFrontend())
	ctx := router.WithExport(context.Background(), router.ExportInfo{SiteOrigin: site, LiveBase: "https://app.example.com/_fletch/live", Credentials: true})
	rec := serveRec(app.Handler(), httptest.NewRequest(http.MethodGet, "/counter", nil).WithContext(ctx))
	body := rec.Body.String()
	for _, want := range []string{`data-f-sid=""`, `data-f-endpoint="https://app.example.com/_fletch/live/counter"`, `data-f-proto="2"`, `data-f-cred="include"`, `data-f-fp="` + splitTpl.Fingerprint + `"`, `<b id="n"><!--f0-->0<!--/f0--></b>`, `data-f-build="` + fletch.BuildID() + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("shell missing %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, "data-f-csrf") || rec.Header().Get("Cache-Control") != "public, max-age=0, must-revalidate" {
		t.Fatalf("shell leaked a token or is no-store: %v\n%s", rec.Header(), body)
	}

	empty := router.WithExport(context.Background(), router.ExportInfo{ShellEmpty: true})
	body = serveRec(app.Handler(), httptest.NewRequest(http.MethodGet, "/counter", nil).WithContext(empty)).Body.String()
	if !strings.Contains(body, `data-f-endpoint="/_fletch/live/counter"`) || strings.Contains(body, `id="n"`) {
		t.Fatalf("empty shell with the default base:\n%s", body)
	}

	probe := router.WithExport(context.Background(), router.ExportInfo{SiteOrigin: site, Probe: true})
	post := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("x=1")).WithContext(probe)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", site)
		return serveRec(app.Handler(), r)
	}
	if rec := post("/contact"); rec.Code != http.StatusNoContent || rec.Header().Get(router.ProbeHeader) != "reached" || rec.Body.Len() != 0 {
		t.Fatalf("router probe of a Forms path = %d %v %q", rec.Code, rec.Header(), rec.Body)
	}
	if rec := post("/other"); rec.Code != http.StatusForbidden || rec.Header().Get(router.ProbeHeader) != "" {
		t.Fatalf("router probe of a CSRF-guarded path = %d %v", rec.Code, rec.Header())
	}
}

func TestStaticFrontendCrossOriginJoin(t *testing.T) {
	srv := httptest.NewServer(splitApp(t, defaultFrontend()).Handler())
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/_fletch/live/counter"
	if _, res, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://evil.example"}}}); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin socket: %v", err)
	}
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {site}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	read := func() string {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	c.Write(ctx, websocket.MessageText, []byte(`{"t":"join","sid":"","shell":true,"v":2,"fp":"`+splitTpl.Fingerprint+`","url":"/counter"}`))
	if f := read(); !strings.Contains(f, `"rec":"remount"`) || !strings.Contains(f, `"sid":"`) {
		t.Fatalf("shell join = %s", f)
	}
	c.Write(ctx, websocket.MessageText, []byte(`{"t":"evt","ref":1,"h":"h0"}`))
	if f := read(); !strings.Contains(f, `"0":"1"`) {
		t.Fatalf("event diff = %s", f)
	}
}
