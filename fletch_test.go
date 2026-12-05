package fletch

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/data/sqlite"
	imgrt "github.com/fletchhq/fletch/elements/img/rt"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/storage"
)

type fakeMailer struct{}

func (fakeMailer) Send(context.Context, mail.Message) error { return nil }
func (fakeMailer) Describe() mail.Description {
	return mail.Description{Provider: "mail.fake", Settings: map[string]string{"token": "[redacted]", "password": "hunter2", "host": "smtp.example.com"}}
}

func get(app *App, path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	return rec
}

func TestInspectReportsConfiguredProviders(t *testing.T) {
	app := New(
		WithMailer(fakeMailer{}),
		WithImages(images.New(images.WithPresets(images.Preset{
			Name: "avatar", Widths: []int{48, 96}, Aspect: images.Ratio(1, 1), Fit: images.Cover,
			Formats: []images.Format{images.WebP, images.JPEG},
		}))),
		WithAssets(assets.NewFSResolver(fstest.MapFS{}, assets.Manifest{Entries: map[string]assets.Asset{
			"app.css": {Logical: "app.css", URL: "/assets/app.1234.css"},
		}}, assets.WithCDN("https://cdn.example.com"))),
	)
	rep := app.Inspect()
	if rep.Fletch != Version || len(rep.Subsystems) != 9 {
		t.Fatalf("report = %+v", rep)
	}
	m := rep.Subsystems["mailer"]
	if m.Provider != "mail.fake" || m.Settings["token"] != "[redacted]" || m.Settings["host"] != "smtp.example.com" {
		t.Errorf("mailer = %+v", m)
	}
	if m.Settings["password"] != "[redacted]" {
		t.Errorf("a provider that leaks a secret setting is not redacted: %+v", m.Settings)
	}
	if rep.Assets.CDN != "https://cdn.example.com" || rep.Assets.Manifest.Entries != 1 {
		t.Errorf("assets = %+v", rep.Assets)
	}
	if len(rep.Images.Presets) != 1 {
		t.Fatalf("images = %+v", rep.Images)
	}
	p := rep.Images.Presets[0]
	if p.Name != "avatar" || p.Aspect != "1:1" || p.Fit != "cover" || strings.Join(p.Formats, ",") != "webp,jpeg" {
		t.Errorf("preset = %+v", p)
	}
	if rep.Elements == nil {
		t.Error("elements must be an empty list, not null")
	}
}

func TestDefaultsAreTheLeafModuleProviders(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	app := New()
	want := map[string]string{
		"storage": "storage.disk", "cache": "cache.memory", "quiver": "quiver.memory",
		"sessions": "auth.memorysessions", "auth": "auth.noauth", "pubsub": "pubsub.memory", "mailer": "mail.outbox",
	}
	subs := app.Inspect().Subsystems
	for name, provider := range want {
		if p := subs[name].Provider; p != provider {
			t.Errorf("%s provider = %q, want %s", name, p, provider)
		}
	}
	if subs["cache"].Settings["max_bytes"] != "67108864" || subs["storage"].Settings["root"] != filepath.Join("data", "uploads") {
		t.Errorf("default settings: cache %v, storage %v", subs["cache"].Settings, subs["storage"].Settings)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("New did I/O: %v", entries)
	}
	if app.Storage() == nil || app.Cache() == nil || app.Quiver() == nil || app.Sessions() == nil || app.Auth() == nil ||
		app.PubSub() == nil || app.Mailer() == nil || app.Assets() == nil || app.Images() == nil {
		t.Error("an accessor returned nil")
	}
	if app.DB() != nil {
		t.Error("DB must be nil without WithDB")
	}
}

func TestHandlerServesRoutesAssetsAndRuntime(t *testing.T) {
	fsys := fstest.MapFS{"app.1234.css": {Data: []byte("body{}")}}
	app := New(
		WithAssets(assets.NewFSResolver(fsys, assets.Manifest{Entries: map[string]assets.Asset{
			"app.css": {Logical: "app.css", URL: "/assets/app.1234.css", ContentType: "text/css"},
		}})),
		WithRoutes(func(r *router.Router) {
			r.Handle(http.MethodGet, "/hello/{name}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "hi "+r.PathValue("name"))
			}))
		}),
	)
	for path, want := range map[string]string{
		"/hello/ada":           "hi ada",
		"/assets/app.1234.css": "body{}",
		client.Path():          "",
	} {
		rec := get(app, path)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("GET %s = %d %q", path, rec.Code, rec.Body.String())
		}
	}
}

type imagesWithHandler struct {
	images.Service
}

func (imagesWithHandler) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "img:"+r.URL.Path) })
}

func TestImagesHandlerIsMounted(t *testing.T) {
	app := New(WithImages(imagesWithHandler{images.New()}))
	rec := get(app, "/_fletch/img/avatar/a.webp")
	if rec.Code != http.StatusOK || rec.Body.String() != "img:/_fletch/img/avatar/a.webp" {
		t.Errorf("GET image = %d %q", rec.Code, rec.Body.String())
	}
	if rec := get(New(), "/_fletch/img/x"); rec.Code != http.StatusNotFound {
		t.Errorf("without a handler: %d", rec.Code)
	}
}

func TestRequestID(t *testing.T) {
	var seen string
	app := New(WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/id", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = RequestIDFrom(r.Context())
		}))
	}))

	rec := get(app, "/id", RequestIDHeader, "abc-123")
	if rec.Header().Get(RequestIDHeader) != "abc-123" || seen != "abc-123" {
		t.Errorf("propagated id: header %q, context %q", rec.Header().Get(RequestIDHeader), seen)
	}

	for _, bad := range []string{"", "has space", "bad\x01id", strings.Repeat("a", 129)} {
		rec = get(app, "/id", RequestIDHeader, bad)
		got := rec.Header().Get(RequestIDHeader)
		if got == "" || got == bad || got != seen {
			t.Errorf("id for %q = header %q, context %q", bad, got, seen)
		}
	}
	a, b := get(app, "/id").Header().Get(RequestIDHeader), get(app, "/id").Header().Get(RequestIDHeader)
	if a == b {
		t.Errorf("generated ids repeat: %q", a)
	}
}

func TestRecoverAnswers500WithoutLeaking(t *testing.T) {
	var logs bytes.Buffer
	prev := slogDefault(&logs)
	defer prev()
	app := New(WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/boom", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("secret-detail")
		}))
		r.Handle(http.MethodGet, "/late", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "partial")
			panic("late")
		}))
		r.Handle(http.MethodGet, "/abort", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic(http.ErrAbortHandler)
		}))
	}))

	rec := get(app, "/boom", RequestIDHeader, "req-1")
	body := rec.Body.String()
	if rec.Code != http.StatusInternalServerError || strings.Contains(body, "secret-detail") || strings.Contains(body, "goroutine") || strings.Contains(body, ".go:") {
		t.Errorf("panic response = %d %q", rec.Code, body)
	}
	if rec.Header().Get(RequestIDHeader) != "req-1" {
		t.Errorf("request id lost on panic: %v", rec.Header())
	}
	if l := logs.String(); !strings.Contains(l, "secret-detail") || !strings.Contains(l, "req-1") {
		t.Errorf("panic not logged with its request id: %s", l)
	}

	if rec := get(app, "/late"); rec.Code != http.StatusOK || rec.Body.String() != "partial" {
		t.Errorf("a panic after the response started must not rewrite it: %d %q", rec.Code, rec.Body.String())
	}

	func() {
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Error("http.ErrAbortHandler must pass through")
			}
		}()
		get(app, "/abort")
	}()
}

func TestWithDBBacksHandlersAndDefaults(t *testing.T) {
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	var got *sql.DB
	app := New(WithDB(db.DB), WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/db", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = DB(r.Context())
		}))
	}))
	get(app, "/db")
	if got != db.DB || app.DB() != db.DB {
		t.Errorf("DB(ctx) = %p, App.DB = %p, want %p", got, app.DB(), db.DB)
	}
	subs := app.Inspect().Subsystems
	if p := subs["quiver"].Provider; p != "quiver.sqlite" {
		t.Errorf("queue with a SQLite DB = %q", p)
	}
	if p := subs["sessions"].Provider; p != "auth.dbsessions" {
		t.Errorf("sessions with a DB = %q", p)
	}

	if DB(context.Background()) != nil {
		t.Error("DB without a configured database must be nil")
	}

	explicit := New(WithDB(db.DB), WithSessions(auth.MemorySessions()), WithQuiver(quiver.Memory()))
	esubs := explicit.Inspect().Subsystems
	if esubs["sessions"].Provider != "auth.memorysessions" || esubs["quiver"].Provider != "quiver.memory" {
		t.Errorf("explicit providers must win over the DB defaults: %+v", esubs)
	}
}

// dbView shows what fletch.DB finds in Mount, as a Live view would.
type dbView struct{ found string }

var dbViewTpl = slot.Template{
	Statics: []string{`<p><!--f0-->`, `<!--/f0--></p>`}, Kinds: []slot.SlotKind{slot.Text}, Names: []string{""},
	Fingerprint: slot.Fingerprint([]string{`<p><!--f0-->`, `<!--/f0--></p>`}, []slot.SlotKind{slot.Text}, []string{""}),
}

func (v *dbView) Mount(c *live.Ctx) error {
	v.found = "none"
	if DB(c) != nil {
		v.found = "db"
	}
	return nil
}

func (v *dbView) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{Template: dbViewTpl, Dynamic: map[int]any{0: v.found}}
}

func TestMountLiveRegistersANamedLiveRoute(t *testing.T) {
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	app := New(WithDB(db.DB), WithRoutes(func(r *router.Router) {
		MountLive(r, "home", "/", func() live.Component { return &dbView{} })
		r.Handle(http.MethodGet, "/plain", Live(func() live.Component { return &dbView{} }))
	}))
	if u, err := app.Router().URL("home"); err != nil || u != "/" {
		t.Errorf("URL(home) = %q %v", u, err)
	}
	var kind string
	for _, rt := range app.Router().RouteTable() {
		if rt.Path == "/" {
			kind = rt.Kind
		}
	}
	if kind != "live" {
		t.Errorf("route kind = %q, want live", kind)
	}
	for _, path := range []string{"/", "/plain"} {
		rec := get(app, path)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<!--f0-->db<!--/f0-->") {
			t.Errorf("GET %s = %d %q", path, rec.Code, rec.Body.String())
		}
	}
}

var clickTpl = func() slot.Template {
	statics := []string{`<p><!--f0-->`, `<!--/f0--></p><button data-f-click="h0">+</button>`}
	kinds := []slot.SlotKind{slot.Text}
	names := []string{""}
	return slot.Template{Fingerprint: slot.Fingerprint(statics, kinds, names), Statics: statics, Kinds: kinds, Names: names}
}()

type clickView struct{ n int }

func (v *clickView) Mount(*live.Ctx) error { return nil }
func (v *clickView) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{
		Template: clickTpl,
		Dynamic:  map[int]any{0: strconv.Itoa(v.n)},
		Handlers: map[string]slot.Handler{"h0": func(context.Context) error { v.n++; return nil }},
	}
}

// TestMountLiveServesSSEPost drives a MountLive page over SSE+POST through
// the app's router: the join POST opens the stream and an action POST
// reaches the view, neither answered 405.
func TestMountLiveServesSSEPost(t *testing.T) {
	app := New(WithRoutes(func(r *router.Router) {
		MountLive(r, "counter", "/counter", func() live.Component { return &clickView{} }, live.WithTransport(live.TransportSSE))
	}))
	methods := map[string]bool{}
	for _, rt := range app.Router().RouteTable() {
		if rt.Path == "/counter" && rt.Kind == "live" {
			methods[rt.Method] = true
		}
	}
	if !methods[http.MethodGet] || !methods[http.MethodPost] || len(methods) != 2 {
		t.Fatalf("live routes for /counter = %v, want GET and POST", methods)
	}
	if u, err := app.Router().URL("counter"); err != nil || u != "/counter" {
		t.Fatalf("URL(counter) = %q %v", u, err)
	}

	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/counter")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	sid := regexp.MustCompile(`data-f-sid="([^"]+)"`).FindSubmatch(page)
	fp := regexp.MustCompile(`data-f-fp="([^"]+)"`).FindSubmatch(page)
	if res.StatusCode != http.StatusOK || sid == nil || fp == nil {
		t.Fatalf("GET /counter = %d %s", res.StatusCode, page)
	}

	join, _ := json.Marshal(map[string]any{"t": "join", "sid": string(sid[1]), "fp": string(fp[1])})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/counter", bytes.NewReader(join))
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stream.Body.Close() })
	if stream.StatusCode != http.StatusOK || stream.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("join POST = %d %q", stream.StatusCode, stream.Header.Get("Content-Type"))
	}
	events := make(chan string, 16)
	go func() {
		defer close(events)
		sc := bufio.NewScanner(stream.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				events <- d
			}
		}
	}()
	next := func() string {
		t.Helper()
		select {
		case d, ok := <-events:
			if !ok {
				t.Fatal("stream ended")
			}
			return d
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for an SSE event")
		}
		return ""
	}
	var open struct{ T, C string }
	if d := next(); json.Unmarshal([]byte(d), &open) != nil || open.T != "open" || open.C == "" {
		t.Fatalf("first event %s, want open", d)
	}
	if d := next(); !strings.Contains(d, `"t":"mount"`) {
		t.Fatalf("second event %s, want mount", d)
	}

	evt, _ := json.Marshal(map[string]any{"t": "evt", "c": open.C, "ref": 1, "h": "h0"})
	post, err := http.Post(srv.URL+"/counter", "application/json", bytes.NewReader(evt))
	if err != nil {
		t.Fatal(err)
	}
	post.Body.Close()
	if post.StatusCode != http.StatusAccepted {
		t.Fatalf("action POST = %d, want 202", post.StatusCode)
	}
	if d := next(); d != `{"d":{"0":"1"},"ref":1,"seq":2,"t":"diff"}` {
		t.Fatalf("action diff = %s", d)
	}
}

func TestHandleInspectFlag(t *testing.T) {
	app := New(WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/x", http.NotFoundHandler(), router.WithName("x"))
	}))

	var out bytes.Buffer
	if app.HandleInspectFlag([]string{"--addr", ":8080"}, &out) || out.Len() != 0 {
		t.Fatalf("handled args without the flag: %q", out.String())
	}

	out.Reset()
	if !app.HandleInspectFlag([]string{"--fletch-inspect"}, &out) {
		t.Fatal("flag not handled")
	}
	var rep struct {
		Fletch     string
		Subsystems map[string]struct{ Provider string }
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Fletch != Version || len(rep.Subsystems) != 9 {
		t.Errorf("full report = %v %+v\n%s", err, rep, out.String())
	}

	for args, key := range map[string]string{"subsystems": "mailer", "routes": `"/x"`} {
		for _, argv := range [][]string{{"--fletch-inspect", args}, {"--fletch-inspect=" + args}} {
			out.Reset()
			if !app.HandleInspectFlag(argv, &out) || !strings.Contains(out.String(), key) {
				t.Errorf("%v = %q", argv, out.String())
			}
		}
	}

	out.Reset()
	app.HandleInspectFlag([]string{"--fletch-inspect", "nope"}, &out)
	if !strings.Contains(out.String(), "unknown section") {
		t.Errorf("unknown section = %q", out.String())
	}
}

func TestNewDoesNoIO(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	db, err := sqlite.Open(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	New(WithDB(db.DB))
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("New touched the file system: %v", names)
	}
}

func slogDefault(w io.Writer) (restore func()) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(w, nil)))
	return func() { slog.SetDefault(prev) }
}

type fakeImages struct{ images.Service }

func (fakeImages) Picture(_ context.Context, ref images.Ref, preset string) (images.Picture, error) {
	return images.Picture{Src: "/img/" + preset + "/" + ref.Key(), Type: "image/jpeg"}, nil
}
func (fakeImages) Describe() images.Description { return images.Description{Provider: "images.fake"} }
func (fakeImages) Handler() http.Handler        { return nil }

func renderEnvApp(extra func(r *router.Router)) *App {
	return New(
		WithAssets(assets.NewFSResolver(fstest.MapFS{}, assets.Manifest{Entries: map[string]assets.Asset{
			"app.css": {Logical: "app.css", URL: "https://cdn.example.com/assets/app.1234.css"},
		}})),
		WithImages(fakeImages{}),
		WithRoutes(extra),
	)
}

func renderBoth(ctx context.Context) string {
	var b strings.Builder
	b.WriteString(crest.AssetURL(ctx, "app.css"))
	b.WriteString("|")
	if err := imgrt.Picture(images.Static("a.jpg"), imgrt.Options{Preset: "hero"}, "x").Render(ctx, &b); err != nil {
		b.WriteString("ERR:" + err.Error())
	}
	return b.String()
}

func TestRenderContextReachesHTTPHandlers(t *testing.T) {
	app := renderEnvApp(func(r *router.Router) {
		r.Handle(http.MethodGet, "/page", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, renderBoth(r.Context()))
		}))
	})
	body := get(app, "/page").Body.String()
	if !strings.Contains(body, "https://cdn.example.com/assets/app.1234.css|") || !strings.Contains(body, "/img/hero/a.jpg") || strings.Contains(body, "ERR:") {
		t.Errorf("body = %q", body)
	}
}

type envViewT struct{ out string }

func (v *envViewT) Mount(c *live.Ctx) error { v.out = renderBoth(c); return nil }
func (v *envViewT) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{Template: dbViewTpl, Dynamic: map[int]any{0: v.out}}
}

func TestRenderContextReachesLiveRenders(t *testing.T) {
	app := renderEnvApp(func(r *router.Router) {
		MountLive(r, "home", "/", func() live.Component { return &envViewT{} })
		r.Handle(http.MethodGet, "/plain", Live(func() live.Component { return &envViewT{} }))
	})
	for _, path := range []string{"/", "/plain"} {
		body := get(app, path).Body.String()
		if !strings.Contains(body, "https://cdn.example.com/assets/app.1234.css|") || !strings.Contains(body, "/img/hero/a.jpg") || strings.Contains(body, "ERR:") {
			t.Errorf("GET %s = %q", path, body)
		}
	}
}

func TestRecoverAfterEarlyHintsAnswers500(t *testing.T) {
	var logs bytes.Buffer
	defer slogDefault(&logs)()
	app := New(WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/hints", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Add("Link", "</a.css>; rel=preload; as=style")
			w.WriteHeader(http.StatusEarlyHints)
			panic("after hints")
		}))
	}))
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/hints")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", resp.StatusCode)
	}
}

type leakyAssets struct{ assets.Resolver }

func (leakyAssets) Handler() http.Handler { return http.NotFoundHandler() }

func (leakyAssets) Describe() assets.Description {
	return assets.Description{
		Provider: "assets.leaky",
		Settings: map[string]string{"api_token": "tok-123", "bucket": "b"},
		CDN:      "https://user:pa55@cdn.example.com/p?sig=zzz#frag",
	}
}

func TestInspectRedactsAssetSettingsAndCDN(t *testing.T) {
	app := New(WithAssets(leakyAssets{}))
	rep := app.Inspect()
	b, _ := json.Marshal(rep)
	for _, secret := range []string{"tok-123", "pa55", "user:", "sig=zzz", "frag"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("inspect leaks %q: %s", secret, b)
		}
	}
	if rep.Assets.CDN != "https://cdn.example.com/p" || rep.Subsystems["assets"].Settings["bucket"] != "b" {
		t.Errorf("assets inspect = %+v %+v", rep.Assets, rep.Subsystems["assets"])
	}
}

type cdnAssets struct {
	leakyAssets
	cdn string
}

func (c cdnAssets) Describe() assets.Description {
	d := c.leakyAssets.Describe()
	d.CDN = c.cdn
	return d
}

func TestInspectSuppressesNonHTTPCDN(t *testing.T) {
	for _, cdn := range []string{"https:fixture-placeholder", "https://:443/assets", "mailto:ops@example.com?body=tok", "javascript:alert(1)", "//cdn.example.com/p", "cdn.example.com/p", "ftp://user:pw@cdn.example.com/p", "%zz"} {
		rep := New(WithAssets(cdnAssets{cdn: cdn})).Inspect()
		b, _ := json.Marshal(rep.Assets)
		if rep.Assets.CDN != "[redacted]" {
			t.Errorf("CDN %q: inspect shows %q: %s", cdn, rep.Assets.CDN, b)
		}
	}
	if rep := New(WithAssets(cdnAssets{})).Inspect(); rep.Assets.CDN != "" {
		t.Errorf("empty CDN shows %q", rep.Assets.CDN)
	}
}

type prefixElement struct{}

func (prefixElement) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{Tag: "x:", Prefix: true, Version: "3", Mode: plugin.StaticOnly, Attrs: []plugin.AttrSpec{{Name: "n", Type: plugin.String}}}
}

func (prefixElement) Build(context.Context, *plugin.BuildContext, *ast.Element) (plugin.Result, error) {
	return plugin.Result{}, nil
}

func TestInspectKeepsElementVersionAndPrefix(t *testing.T) {
	els := New(WithElements(prefixElement{})).Inspect().Elements
	if len(els) != 1 || els[0].Tag != "x:" || !els[0].Prefix || els[0].Version != "3" || len(els[0].Attrs) != 1 {
		t.Fatalf("elements = %+v", els)
	}
}

type obsSpanKey struct{}

// fakeObservability records every observer call in one list.
type fakeObservability struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeObservability) add(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeObservability) has(s string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.calls, s)
}

func (f *fakeObservability) RouterObserver() router.Observer { return f }
func (f *fakeObservability) LiveObserver() live.Observer     { return f }
func (f *fakeObservability) QuiverObserver() quiver.Observer { return f }
func (f *fakeObservability) MetricsPath() string             { return "/metrics" }
func (f *fakeObservability) MetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "fake_metric 1\n") })
}
func (f *fakeObservability) Describe() (string, map[string]string) {
	return "obs.fake", map[string]string{"endpoint": "collector:4317", "api_key": "s3cret"}
}

func (f *fakeObservability) StartRequest(ctx context.Context, method, pattern string) (context.Context, func(int, error)) {
	return context.WithValue(ctx, obsSpanKey{}, "request"), func(status int, _ error) {
		f.add(method + " " + pattern + " " + strconv.Itoa(status))
	}
}

func (f *fakeObservability) StartMount(ctx context.Context, view string) (context.Context, func(error)) {
	parent, _ := ctx.Value(obsSpanKey{}).(string)
	f.add("mount " + view + " in " + parent)
	return ctx, func(error) {}
}

func (f *fakeObservability) StartEvent(ctx context.Context, view, event string) (context.Context, func(error)) {
	f.add("event " + view + " " + event)
	return ctx, func(error) {}
}

func (f *fakeObservability) SessionChanged(view, change string, _, _ int) { f.add(change + " " + view) }
func (f *fakeObservability) SessionMemory(view string, sessionBytes, _ int64) {
	if sessionBytes > 0 {
		f.add("memory " + view)
	}
}

func (f *fakeObservability) StartEnqueue(ctx context.Context, kind string) (context.Context, string, func(error)) {
	return ctx, "trace-" + kind, func(error) { f.add("enqueue " + kind) }
}

func (f *fakeObservability) StartJob(ctx context.Context, j *quiver.RawJob) (context.Context, func(error)) {
	return ctx, func(error) { f.add("run " + j.Kind + " " + j.Trace) }
}

type obsPingJob struct{}

func (obsPingJob) Kind() string { return "obs-ping" }

func TestWithObservabilityWiresRouterLiveQueueAndMetrics(t *testing.T) {
	o := &fakeObservability{}
	app := New(WithObservability(o), WithRoutes(func(r *router.Router) {
		MountLive(r, "counter", "/counter", func() live.Component { return &clickView{} })
	}))

	if rec := get(app, "/counter"); rec.Code != http.StatusOK {
		t.Fatalf("GET /counter = %d", rec.Code)
	}
	if rec := get(app, "/metrics"); rec.Code != http.StatusOK || rec.Body.String() != "fake_metric 1\n" {
		t.Fatalf("GET /metrics = %d %q", rec.Code, rec.Body.String())
	}
	quiver.Handle(app.Quiver(), func(context.Context, *quiver.Job[obsPingJob]) error { return nil })
	if _, err := quiver.Enqueue(context.Background(), app.Quiver(), obsPingJob{}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Quiver().RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}

	view := "fletch.clickView"
	for _, want := range []string{
		"GET /counter 200",
		"mount " + view + " in request",
		"open " + view,
		"memory " + view,
		"GET /metrics 200",
		"enqueue obs-ping",
		"run obs-ping trace-obs-ping",
	} {
		if !o.has(want) {
			t.Errorf("observer calls %q lack %q", o.calls, want)
		}
	}

	sub := app.Inspect().Subsystems["observability"]
	if sub.Provider != "obs.fake" || sub.Settings["api_key"] != "[redacted]" || sub.Settings["endpoint"] != "collector:4317" {
		t.Fatalf("observability subsystem = %+v", sub)
	}
	if _, ok := New().Inspect().Subsystems["observability"]; ok {
		t.Fatal("an app without WithObservability reports an observability subsystem")
	}
}

// TestRouterCSRFLetsLiveSSEThrough installs CSRF router-wide, as its doc
// says, and drives a Live page over SSE+POST the way the runtime does:
// with the token from the dead render's root in X-CSRF-Token.
func TestRouterCSRFLetsLiveSSEThrough(t *testing.T) {
	mw, err := CSRF([]byte("0123456789abcdef0123456789abcdef"), auth.WithCSRFSecure(false))
	if err != nil {
		t.Fatal(err)
	}
	app := New(WithRoutes(func(r *router.Router) {
		r.Use(mw)
		MountLive(r, "counter", "/counter", func() live.Component { return &clickView{} }, live.WithTransport(live.TransportSSE))
	}))
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/counter")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	sid := regexp.MustCompile(`data-f-sid="([^"]+)"`).FindSubmatch(page)
	fp := regexp.MustCompile(`data-f-fp="([^"]+)"`).FindSubmatch(page)
	tok := regexp.MustCompile(`data-f-csrf="([^"]+)"`).FindSubmatch(page)
	cks := res.Cookies()
	if res.StatusCode != http.StatusOK || sid == nil || fp == nil || tok == nil || len(cks) != 1 || !strings.HasPrefix(cks[0].Value, string(tok[1])+".") {
		t.Fatalf("GET /counter = %d, cookies %v: %s", res.StatusCode, cks, page)
	}

	do := func(ctx context.Context, body map[string]any, withToken bool) *http.Response {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/counter", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if body["t"] == "join" {
			req.Header.Set("Accept", "text/event-stream")
		}
		if withToken {
			req.Header.Set("X-CSRF-Token", string(tok[1]))
		}
		req.AddCookie(cks[0])
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	join := map[string]any{"t": "join", "sid": string(sid[1]), "fp": string(fp[1])}
	if res := do(context.Background(), join, false); res.StatusCode != http.StatusForbidden {
		t.Fatalf("join without the token = %d, want 403", res.StatusCode)
	} else {
		res.Body.Close()
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream := do(ctx, join, true)
	t.Cleanup(func() { stream.Body.Close() })
	if stream.StatusCode != http.StatusOK {
		t.Fatalf("join with the token = %d", stream.StatusCode)
	}
	events := make(chan string, 16)
	go func() {
		defer close(events)
		sc := bufio.NewScanner(stream.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				events <- d
			}
		}
	}()
	next := func() string {
		t.Helper()
		select {
		case d := <-events:
			return d
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for an SSE event")
		}
		return ""
	}
	var open struct{ T, C string }
	if d := next(); json.Unmarshal([]byte(d), &open) != nil || open.T != "open" {
		t.Fatalf("first event %s, want open", d)
	}
	if d := next(); !strings.Contains(d, `"t":"mount"`) {
		t.Fatalf("second event %s, want mount", d)
	}
	evt := map[string]any{"t": "evt", "c": open.C, "ref": 1, "h": "h0"}
	if res := do(context.Background(), evt, false); res.StatusCode != http.StatusForbidden {
		t.Fatalf("event without the token = %d, want 403", res.StatusCode)
	}
	if res := do(context.Background(), evt, true); res.StatusCode != http.StatusAccepted {
		t.Fatalf("event with the token = %d, want 202", res.StatusCode)
	}
	if d := next(); d != `{"d":{"0":"1"},"ref":1,"seq":2,"t":"diff"}` {
		t.Fatalf("action diff = %s", d)
	}
}

func TestWithStorageFeedsStoredImages(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	store := storage.Memory()
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 400, 300))); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), "up/a.png", &pngBytes); err != nil {
		t.Fatal(err)
	}
	allow := images.AuthorizerFunc(func(context.Context, images.Ref) error { return nil })
	preset := images.Preset{Name: "card", Widths: []int{200}, Formats: []images.Format{images.PNG}}
	app := New(WithStorage(store), WithImageOptions(images.WithPresets(preset), images.WithAuthorizer(allow)))

	pic, err := app.Images().Picture(context.Background(), images.Stored("up/a.png"), "card")
	if err != nil || pic.Width != 200 || pic.Height != 150 {
		t.Fatalf("Picture = %+v, %v", pic, err)
	}
	rec := get(app, pic.Src)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("GET %s = %d %s", pic.Src, rec.Code, rec.Header().Get("Content-Type"))
	}
	if _, err := app.Images().Picture(context.Background(), images.Stored("up/missing.png"), "card"); !errors.Is(err, images.ErrNotFound) {
		t.Errorf("missing upload: err = %v, want ErrNotFound", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("memory storage wrote variants to disk: %v", entries)
	}
}

func TestWithImagesReplacesTheStorageWiring(t *testing.T) {
	svc := images.New(images.WithVariants(images.MemoryVariants()))
	app := New(WithStorage(storage.Memory()), WithImageOptions(images.WithMaxPixels(1)), WithImages(svc))
	if app.Images() != svc {
		t.Error("WithImages did not win")
	}
}
