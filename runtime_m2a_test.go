package fletch

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/router"
)

type testModule struct {
	name string
	err  error
}

func (m testModule) Name() string { return m.name }
func (m testModule) Register(a *App) error {
	if m.err != nil {
		return m.err
	}
	a.Router().Handle(http.MethodGet, "/"+m.name, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, m.name)
	}))
	return nil
}

func TestMountModulesAndUse(t *testing.T) {
	a := New()
	if err := a.Mount(testModule{name: "billing"}, testModule{name: "orders"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Mount(testModule{name: "billing"}); err == nil || !strings.Contains(err.Error(), "already mounted") {
		t.Fatalf("duplicate mount: %v", err)
	}
	if err := a.Mount(testModule{name: "broken", err: errors.New("boom")}); err == nil || !strings.Contains(err.Error(), "broken: boom") {
		t.Fatalf("failing Register: %v", err)
	}
	if err := a.Mount(testModule{}); err == nil {
		t.Fatal("empty module name accepted")
	}
	if got := strings.Join(a.Modules(), ","); got != "billing,orders" {
		t.Fatalf("Modules = %s", got)
	}
	a.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Global", "1")
			next.ServeHTTP(w, r)
		})
	})
	rec := get(a, "/orders")
	if rec.Body.String() != "orders" || rec.Header().Get("X-Global") != "1" {
		t.Fatalf("GET /orders = %q, X-Global %q", rec.Body.String(), rec.Header().Get("X-Global"))
	}
}

type fakePinger struct{ err error }

func (p fakePinger) Ping(context.Context) error { return p.err }

func TestHealthEndpoints(t *testing.T) {
	broken := fakePinger{errors.New("dial tcp 10.0.0.5:5432: password authentication failed")}
	a := New(WithPinger("search", fakePinger{}))
	if rec := get(a, "/healthz"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("/healthz = %d %s", rec.Code, rec.Body)
	}
	rec := get(a, "/readyz")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"search":"ok"`) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("/readyz = %d %s", rec.Code, rec.Body)
	}

	down := New(WithPinger("search", broken))
	rec = get(down, "/readyz")
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), `"search":"down"`) || strings.Contains(rec.Body.String(), "password") {
		t.Fatalf("failing /readyz = %d %s", rec.Code, rec.Body)
	}
	down.stopping.Store(true)
	if rec := get(down, "/readyz"); rec.Code != 503 || !strings.Contains(rec.Body.String(), "stopping") {
		t.Fatalf("/readyz while stopping = %d %s", rec.Code, rec.Body)
	}

	own := New(WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/healthz", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "mine") }))
	}))
	if rec := get(own, "/healthz"); rec.Body.String() != "mine" {
		t.Fatalf("app's own /healthz = %q", rec.Body.String())
	}
	if rec := get(New(WithoutHealthChecks()), "/readyz"); rec.Code != 404 {
		t.Fatalf("WithoutHealthChecks /readyz = %d", rec.Code)
	}
	if rec := get(New(WithHealthPaths("/live", "")), "/live"); rec.Code != 200 {
		t.Fatalf("moved liveness = %d", rec.Code)
	}
}

// fakePool stands in for a data/postgres.Pool: an embedded *sql.DB, a
// replica, a native pool behind Pool(), and Close.
type fakePool struct {
	*sql.DB
	replica *sql.DB
	native  *nativePoolT
	closed  atomic.Bool
}

type nativePoolT struct{ pings atomic.Int32 }

func (n *nativePoolT) Ping(context.Context) error { n.pings.Add(1); return nil }

func (p *fakePool) Pool() *nativePoolT { return p.native }
func (p *fakePool) Replica() *sql.DB   { return p.replica }
func (p *fakePool) Close() error       { p.closed.Store(true); return nil }
func openTestDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db.DB
}

func TestPgxPoolAndReadDB(t *testing.T) {
	primary, replica := openTestDB(t, "p.db"), openTestDB(t, "r.db")
	pool := &fakePool{DB: primary, replica: replica, native: &nativePoolT{}}
	var gotPool *fakePool
	var gotNative *nativePoolT
	var gotRead, gotDB *sql.DB
	var okP, okN, okWrong bool
	a := New(WithPgxPool(pool), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/x", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			gotPool, okP = Pool[*fakePool](r.Context())
			gotNative, okN = Pool[*nativePoolT](r.Context())
			_, okWrong = Pool[*sql.Tx](r.Context())
			gotRead, gotDB = ReadDB(r.Context()), DB(r.Context())
		}))
	}))
	get(a, "/x")
	if !okP || gotPool != pool || !okN || gotNative != pool.native || okWrong {
		t.Fatalf("Pool: %v %v %v", okP, okN, okWrong)
	}
	if gotDB != primary || gotRead != replica || a.DB() != primary {
		t.Fatal("DB/ReadDB do not follow the pool's primary and replica")
	}
	if rec := get(a, "/readyz"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"pool":"ok"`) || pool.native.pings.Load() != 1 {
		t.Fatalf("/readyz = %s, native pings %d", rec.Body, pool.native.pings.Load())
	}
	a.closeProviders()
	if !pool.closed.Load() {
		t.Fatal("closeProviders did not close the pool")
	}
	if ReadDB(context.Background()) != nil {
		t.Fatal("ReadDB outside a request")
	}
}

func TestMemoryQueueGuard(t *testing.T) {
	a := New()
	a.memQueue = true
	t.Setenv("FLETCH_DEV", "")
	if _, err := a.Start(context.Background()); !errors.Is(err, errMemoryQueue) {
		t.Fatalf("Start = %v, want the memory-queue refusal", err)
	}
	ok := New(WithAllowMemoryQueue())
	ok.memQueue = true
	ctx, cancel := context.WithCancel(context.Background())
	done, err := ok.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	t.Setenv("FLETCH_DEV", "1")
	if err := a.checkQueue(); err != nil {
		t.Fatalf("dev mode: %v", err)
	}
}

var sidRE = regexp.MustCompile(`data-f-sid="([^"]+)"`)
var fpRE = regexp.MustCompile(`data-f-fp="([^"]+)"`)

// liveJoin dead-renders path on srv with cookie and joins its session over
// a WebSocket.
func liveJoin(t *testing.T, base, path string, cookie *http.Cookie) *websocket.Conn {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	m, f := sidRE.FindStringSubmatch(string(b)), fpRE.FindStringSubmatch(string(b))
	if m == nil || f == nil {
		t.Fatalf("dead render %d:\n%s", res.StatusCode, b)
	}
	hdr := http.Header{}
	if cookie != nil {
		hdr.Set("Cookie", cookie.Name+"="+cookie.Value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+path, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	j, _ := json.Marshal(map[string]string{"t": "join", "sid": m[1], "fp": f[1]})
	_ = c.Write(ctx, websocket.MessageText, j)
	if _, _, err := c.Read(ctx); err != nil {
		t.Fatal(err)
	}
	return c
}

func closeOf(t *testing.T, c *websocket.Conn) (frames []string, code websocket.StatusCode) {
	t.Helper()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, b, err := c.Read(ctx)
		cancel()
		if err != nil {
			return frames, websocket.CloseStatus(err)
		}
		frames = append(frames, string(b))
	}
}

// TestGracefulStopSequence serves an app with a Live page and an SSE stream,
// then stops it: /readyz fails during the deregister delay, the socket
// closes with 1001, the stream ends, hooks run in order, and providers close.
func TestGracefulStopSequence(t *testing.T) {
	var mu sync.Mutex
	var order []string
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
	pool := &fakePool{DB: openTestDB(t, "a.db"), native: &nativePoolT{}}
	streaming := make(chan struct{})
	a := New(WithPgxPool(pool), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		MountLive(r, "counter", "/counter", func() live.Component { return &clickView{} })
		r.Handle(http.MethodGet, "/events", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			http.NewResponseController(w).Flush()
			close(streaming)
			<-r.Context().Done()
			note("stream ended")
		}))
	}))
	a.OnStart(func(context.Context) error { note("start"); return nil })
	a.OnShutdown(func(context.Context) error { note("shutdown 1"); return nil })
	a.OnShutdown(func(context.Context) error { note("shutdown 2"); return nil })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- a.serveWith(ctx, ln, serveConfig{deregister: 300 * time.Millisecond, grace: 5 * time.Second, closeProviders: true})
	}()
	waitHTTP(t, base+"/healthz")
	ws := liveJoin(t, base, "/counter", nil)
	go func() {
		res, err := http.Get(base + "/events")
		if err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}()
	<-streaming

	cancel()
	time.Sleep(50 * time.Millisecond)
	res, err := http.Get(base + "/readyz")
	if err != nil {
		t.Fatalf("readyz during the deregister delay: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != 503 {
		t.Fatalf("readyz during the deregister delay = %d, want 503", res.StatusCode)
	}
	if _, code := closeOf(t, ws); code != websocket.StatusGoingAway {
		t.Fatalf("Live socket closed with %v, want 1001", code)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
	mu.Lock()
	got := strings.Join(order, ",")
	mu.Unlock()
	if got != "start,stream ended,shutdown 1,shutdown 2" {
		t.Fatalf("order = %s", got)
	}
	if !pool.closed.Load() {
		t.Fatal("providers were not closed")
	}
}

func waitHTTP(t *testing.T, url string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if res, err := http.Get(url); err == nil {
			res.Body.Close()
			return
		}
	}
	t.Fatalf("%s never answered", url)
}

func TestLogoutEvictsBoundLiveSessions(t *testing.T) {
	secret := bytes.Repeat([]byte("k"), 32)
	var sc *auth.SessionCookie
	a := New(WithRoutes(func(r *router.Router) {
		MountLive(r, "counter", "/counter", func() live.Component { return &clickView{} },
			live.WithSessionBinding(func(r *http.Request) string { return sc.BindingKey(r) }))
		r.Handle(http.MethodPost, "/logout", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = sc.Logout(w, r) }))
	}))
	var err error
	if sc, err = a.SessionCookie(secret, auth.WithSecure(false)); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	login := func(user string) *http.Cookie {
		rec := httptest.NewRecorder()
		if err := sc.Login(rec, httptest.NewRequest("POST", "/login", nil), user, nil); err != nil {
			t.Fatal(err)
		}
		return rec.Result().Cookies()[0]
	}
	alice, bob := login("alice"), login("bob")
	wsAlice, wsBob := liveJoin(t, srv.URL, "/counter", alice), liveJoin(t, srv.URL, "/counter", bob)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/logout", nil)
	req.AddCookie(alice)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	frames, code := closeOf(t, wsAlice)
	if code != websocket.StatusPolicyViolation || len(frames) != 1 || !strings.Contains(frames[0], live.CodeSessionRevoked) {
		t.Fatalf("alice's socket after logout: %v %v", frames, code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = wsBob.Write(ctx, websocket.MessageText, []byte(`{"t":"ping"}`))
	if _, b, err := wsBob.Read(ctx); err != nil || string(b) != `{"t":"pong"}` {
		t.Fatalf("bob's socket: %s %v", b, err)
	}
}

type auditIn struct{ allow bool }

func (in *auditIn) Bind(c *router.Ctx) error {
	in.allow = c.Request().URL.Query().Get("allow") == "1"
	return nil
}

func (in *auditIn) Authorize(context.Context) error {
	if !in.allow {
		return auth.ErrForbidden
	}
	return nil
}

type publicIn struct{ Public }

func (*publicIn) Bind(*router.Ctx) error { return nil }

type fixedAuth struct{}

func (fixedAuth) Authenticate(*http.Request) (string, error) { return "user-9", nil }
func (fixedAuth) Describe() auth.Description                 { return auth.Description{Provider: "fixed"} }

func TestAuditRecordsAuthorizedRoutes(t *testing.T) {
	rec := &audit.MemoryRecorder{}
	a := New(WithAudit(rec), WithAuth(fixedAuth{}), WithRoutes(func(r *router.Router) {
		router.GetText(r, "invoice.void", "/invoices/{id}/void", func(*Ctx, *auditIn) (string, error) { return "ok", nil })
		router.GetText(r, "", "/public", func(*Ctx, *publicIn) (string, error) { return "ok", nil })
		r.Handle(http.MethodGet, "/plain", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = audit.Record(r.Context(), audit.Event{Action: "custom.event"})
		}))
	}))
	if c := get(a, "/invoices/7/void").Code; c != 403 {
		t.Fatalf("denied route = %d", c)
	}
	if c := get(a, "/invoices/7/void?allow=1").Code; c != 200 {
		t.Fatalf("allowed route = %d", c)
	}
	get(a, "/public")
	get(a, "/plain")
	evs := rec.Events()
	if len(evs) != 3 {
		t.Fatalf("events = %+v", evs)
	}
	if e := evs[0]; e.Action != "route.invoice.void" || e.Outcome != audit.Denied || e.Actor != "user-9" || e.Resource != "/invoices/7/void" || e.RequestID == "" {
		t.Fatalf("denied event = %+v", e)
	}
	if e := evs[1]; e.Outcome != audit.Success || e.Metadata["status"] != 200 {
		t.Fatalf("allowed event = %+v", e)
	}
	if evs[2].Action != "custom.event" {
		t.Fatalf("handler event = %+v", evs[2])
	}
}

func TestServeOpenAPI(t *testing.T) {
	spec := []byte(`{"openapi":"3.1.0"}`)
	a := New(WithOpenAPI(spec))
	rec := get(a, "/openapi.json")
	if rec.Code != 200 || rec.Body.String() != string(spec) || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET /openapi.json = %d %q %q", rec.Code, rec.Body, rec.Header().Get("Content-Type"))
	}
	if rec := get(a, "/openapi.json", "If-None-Match", rec.Header().Get("ETag")); rec.Code != 304 {
		t.Fatalf("revalidation = %d", rec.Code)
	}
}

func TestRedactedPanics(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	a := New(WithRedactedPanics(), WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/boom", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic("patient Jane Doe mrn 4471")
		}))
	}))
	if c := get(a, "/boom").Code; c != 500 {
		t.Fatalf("GET /boom = %d", c)
	}
	if strings.Contains(buf.String(), "Jane") || !strings.Contains(buf.String(), "[redacted]") {
		t.Fatalf("log = %s", buf.String())
	}
}

type chartRow struct {
	Label string
	Note  string `fletch:"phi"`
}

type phiView struct {
	Count   int
	Patient string `fletch:"phi"`
	Rows    []chartRow
	secret  string
}

func (v *phiView) Mount(*live.Ctx) error {
	v.Patient, v.secret = "Jane Doe", "s3cret"
	v.Rows = []chartRow{{Label: "bp", Note: "hypertensive"}}
	return nil
}

func (v *phiView) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{Template: clickTpl, Dynamic: map[int]any{0: "x"}}
}

func TestLiveStateRedactsPHI(t *testing.T) {
	withDevAX(t)
	app := New(WithRoutes(func(r *router.Router) {
		MountLive(r, "chart", "/chart", func() live.Component { return &phiView{Count: 3} })
	}))
	if rec := get(app, "/chart"); rec.Code != 200 {
		t.Fatalf("GET /chart = %d", rec.Code)
	}
	code, body := callAX(app, "live_state", `{}`, "127.0.0.1:5555", "application/json")
	if code != 200 || strings.Contains(body, "Jane") || strings.Contains(body, "hypertensive") || strings.Contains(body, "s3cret") {
		t.Fatalf("live_state leaks: %d %s", code, body)
	}
	if !strings.Contains(body, `"Patient":"[redacted]"`) || !strings.Contains(body, `"Note":"[redacted]"`) || !strings.Contains(body, `"Count":3`) || !strings.Contains(body, `"Label":"bp"`) {
		t.Fatalf("live_state state: %s", body)
	}
}

var testMigrations = fstest.MapFS{
	"001_notes.sql": {Data: []byte("-- +fletch up\nCREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL);\n-- +fletch down\nDROP TABLE notes;\n")},
	"002_tags.sql":  {Data: []byte("-- +fletch up\nCREATE TABLE tags (id INTEGER PRIMARY KEY);\n-- +fletch down\nDROP TABLE tags;\n")},
}

func TestDBCommands(t *testing.T) {
	db := openTestDB(t, "app.db")
	seed := migrate.SeederFunc(func(ctx context.Context, tx nock.Executor) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO notes (body) VALUES ('hello')")
		return err
	})
	a := cliApp(WithDB(db), WithMigrations(testMigrations), WithSeeders(seed))
	t.Setenv("NO_COLOR", "1")
	t.Setenv("FLETCH_DEV", "")
	run := func(args ...string) string {
		t.Helper()
		out, errOut, err := runApp(t, a, args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, errOut)
		}
		return out
	}
	if out := run("db", "migrate"); out != "applied 001_notes\napplied 002_tags\n" {
		t.Fatalf("db migrate = %q", out)
	}
	if out := run("migrate"); out != "nothing to do\n" {
		t.Fatalf("migrate (Nock) = %q", out)
	}
	if out := run("db", "status"); !strings.Contains(out, "applied  001_notes") || !strings.Contains(out, "applied  002_tags") {
		t.Fatalf("db status = %q", out)
	}
	if out := run("db", "rollback"); out != "rolled back 002_tags\n" {
		t.Fatalf("db rollback = %q", out)
	}
	if out := run("db", "seed"); out != "seeded 1\n" {
		t.Fatalf("db seed = %q", out)
	}
	if _, _, err := runApp(t, a, "db", "fresh"); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("db fresh outside dev mode: %v", err)
	}
	if out := run("db", "fresh", "--force"); out != "applied 001_notes\napplied 002_tags\n" {
		t.Fatalf("db fresh --force = %q", out)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM notes").Scan(&n); err != nil || n != 0 {
		t.Fatalf("notes after fresh = %d, %v", n, err)
	}
	if _, _, err := runApp(t, a, "db", "nope"); err == nil {
		t.Fatal("unknown db action accepted")
	}
	if _, ok := New().runner(nil, nil, nil).Lookup("db"); ok {
		t.Fatal("an app without Nock or migrations has a db command")
	}
}

func TestNockQueriesReachTheDashboard(t *testing.T) {
	ndb := nock.Wrap(openTestDB(t, "q.db"), nock.SQLite)
	a := New(WithNock(ndb))
	if a.DB() != ndb.StdDB() {
		t.Fatal("WithNock did not become the app's database")
	}
	d := a.newDashboard(&requestRing{}, "http://127.0.0.1:1")
	if d.panel("queries") == nil {
		t.Fatal("no Queries panel for a Nock app")
	}
	release := devHub.activate()
	defer release()
	remove := ndb.AddObserver(a.NockObserver())
	defer remove()
	if _, err := ndb.ExecContext(context.Background(), "CREATE TABLE t (v TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := ndb.ExecContext(context.Background(), "INSERT INTO t (v) VALUES (?)", "abc"); err != nil {
		t.Fatal(err)
	}
	qs := devQueries.list()
	if len(qs) < 2 || qs[0].SQL != "INSERT INTO t (v) VALUES (?)" || len(qs[0].Args) != 1 || qs[0].Args[0] != "abc" ||
		!strings.Contains(qs[0].Caller, "runtime_m2a_test.go:") {
		t.Fatalf("queries = %+v", qs)
	}
	if New().newDashboard(&requestRing{}, "").panel("queries") != nil {
		t.Fatal("Queries panel without Nock")
	}
}

type propagatingObs struct{ fakeObservability }

type incomingTraceKey struct{}

func (p *propagatingObs) RouterObserver() router.Observer { return p }

func (p *propagatingObs) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), incomingTraceKey{}, r.Header.Get("Traceparent"))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func (p *propagatingObs) StartRequest(ctx context.Context, method, pattern string) (context.Context, func(int, error)) {
	parent, _ := ctx.Value(incomingTraceKey{}).(string)
	p.add("request " + pattern + " parent=" + parent)
	return ctx, func(int, error) {}
}

func TestObservabilityMiddlewareRunsBeforeTheRouterObserver(t *testing.T) {
	o := &propagatingObs{}
	rec := &audit.MemoryRecorder{}
	a := New(WithObservability(o), WithAudit(rec), WithAuth(fixedAuth{}), WithRoutes(func(r *router.Router) {
		router.GetText(r, "void", "/void", func(*Ctx, *auditIn) (string, error) { return "ok", nil })
	}))
	get(a, "/void", "Traceparent", "00-abc-def-01")
	if !o.has("request /void parent=00-abc-def-01") {
		t.Fatalf("observer calls = %v", o.calls)
	}
	if evs := rec.Events(); len(evs) != 1 || evs[0].Outcome != audit.Denied {
		t.Fatalf("audit with observability = %+v", evs)
	}
}
