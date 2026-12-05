package obs_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/obs"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// fakeDriver answers every query with one row and fails "fail".
type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return fakeConn{}, nil }

type fakeConn struct{}

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

func (fakeConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	if q == "fail" {
		return nil, errors.New("no such table")
	}
	return driver.RowsAffected(1), nil
}

func (fakeConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	if q == "fail" {
		return nil, errors.New("no such table")
	}
	return &oneRow{}, nil
}

type oneRow struct{ done bool }

func (*oneRow) Columns() []string { return []string{"v"} }
func (*oneRow) Close() error      { return nil }
func (r *oneRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = "x"
	return nil
}

type fakeConnector struct{}

func (fakeConnector) Connect(context.Context) (driver.Conn, error) { return fakeConn{}, nil }
func (fakeConnector) Driver() driver.Driver                        { return fakeDriver{} }

type emailArgs struct{ To string }

func (emailArgs) Kind() string { return "email" }

var orderTpl = func() slot.Template {
	statics := []string{`<p><!--f0-->`, `<!--/f0--></p>`}
	kinds := []slot.SlotKind{slot.Text}
	names := []string{""}
	return slot.Template{Fingerprint: slot.Fingerprint(statics, kinds, names), Statics: statics, Kinds: kinds, Names: names}
}()

// orderView reads the database and enqueues a job on mount and in h0; h1
// runs a failing statement; h2 makes the next render panic, which evicts
// the session.
type orderView struct {
	env   *env
	n     int
	crash bool
}

func (v *orderView) Mount(c *live.Ctx) error {
	var s string
	if err := v.env.db.QueryRowContext(c, "select mount").Scan(&s); err != nil {
		return err
	}
	_, err := quiver.Enqueue(c, v.env.q, emailArgs{To: "mount"})
	return err
}

func (v *orderView) RenderSlots(*slot.Track) slot.Rendered {
	if v.crash {
		panic("crash")
	}
	return slot.Rendered{Template: orderTpl, Dynamic: map[int]any{0: strconv.Itoa(v.n)}, Handlers: map[string]slot.Handler{
		"h0": func(ctx context.Context) error {
			v.n++
			if _, err := v.env.db.ExecContext(ctx, "update orders"); err != nil {
				return err
			}
			_, err := quiver.Enqueue(ctx, v.env.q, emailArgs{To: "event"})
			return err
		},
		"h1": func(ctx context.Context) error {
			_, err := v.env.db.ExecContext(ctx, "fail")
			return err
		},
		"h2": func(context.Context) error {
			v.crash = true
			return nil
		},
	}}
}

type env struct {
	t   *testing.T
	rec *tracetest.SpanRecorder
	p   *obs.Provider
	db  *sql.DB
	q   quiver.Queue
	lh  *live.Handler
	srv *httptest.Server
}

func newEnv(t *testing.T, opts ...live.Option) *env {
	t.Helper()

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	p := obs.New(obs.WithTracerProvider(tp), obs.WithMetricsPath("/metrics"))
	e := &env{t: t, rec: rec, p: p}
	e.db = sql.OpenDB(data.ObserveConnector(fakeConnector{}, p.DataObserver()))
	t.Cleanup(func() { e.db.Close() })
	e.q = quiver.Memory(quiver.WithObserver(p.QuiverObserver()))
	quiver.Handle(e.q, func(ctx context.Context, _ *quiver.Job[emailArgs]) error {
		_, err := e.db.ExecContext(ctx, "insert into sent")
		return err
	})
	opts = append([]live.Option{live.WithObserver(p.LiveObserver()), live.WithSecret([]byte("k"))}, opts...)
	e.lh = live.New(func() live.Component { return &orderView{env: e} }, opts...)

	r := router.New(router.WithObserver(p.RouterObserver()))
	r.Handle(http.MethodGet, "/page", e.lh)
	r.Handle(http.MethodGet, "/api/orders/{id}", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var s string
		if err := e.db.QueryRowContext(req.Context(), "select order").Scan(&s); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if req.PathValue("id") == "0" {
			_, _ = e.db.ExecContext(req.Context(), "fail")
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, s)
	}))
	r.Handle(http.MethodGet, p.MetricsPath(), p.MetricsHandler())
	e.srv = httptest.NewServer(r)
	t.Cleanup(e.srv.Close)
	return e
}

var (
	sidRE = regexp.MustCompile(`data-f-sid="([^"]+)"`)
	fpRE  = regexp.MustCompile(`data-f-fp="([^"]+)"`)
)

func (e *env) get(path string) (int, string) {
	e.t.Helper()
	res, err := http.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (e *env) deadRender() (sid, fp string) {
	e.t.Helper()
	code, body := e.get("/page")
	if code != 200 || sidRE.FindStringSubmatch(body) == nil {
		e.t.Fatalf("dead render %d:\n%s", code, body)
	}
	return sidRE.FindStringSubmatch(body)[1], fpRE.FindStringSubmatch(body)[1]
}

type wsConn struct {
	t *testing.T
	c *websocket.Conn
}

func (e *env) join(sid, fp string) *wsConn {
	e.t.Helper()
	return joinURL(e.t, e.srv.URL+"/page", sid, fp)
}

func joinURL(t *testing.T, url, sid, fp string) *wsConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	w := &wsConn{t: t, c: c}
	w.send(map[string]any{"t": "join", "sid": sid, "fp": fp})
	if got := w.recv(); !strings.Contains(got, `"t":"mount"`) {
		t.Fatalf("join answered %s", got)
	}
	return w
}

func (w *wsConn) send(v any) {
	w.t.Helper()
	b, _ := json.Marshal(v)
	if err := w.c.Write(context.Background(), websocket.MessageText, b); err != nil {
		w.t.Fatal(err)
	}
}

func (w *wsConn) recv() string {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := w.c.Read(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	return string(b)
}

// event runs handler h and waits for its diff, which the session sends
// after the action's span has ended.
func (w *wsConn) event(ref int, h string) string {
	w.t.Helper()
	w.send(map[string]any{"t": "evt", "ref": ref, "h": h})
	return w.recv()
}

func runJobs(t *testing.T, q quiver.Queue) {
	t.Helper()
	if _, err := q.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type spans []sdktrace.ReadOnlySpan

func (ss spans) names() []string {
	var out []string
	for _, s := range ss {
		out = append(out, s.Name())
	}
	return out
}

// one returns the only span that is named name and matches, or fails.
func (ss spans) one(t *testing.T, name string, match func(sdktrace.ReadOnlySpan) bool) sdktrace.ReadOnlySpan {
	t.Helper()
	var found []sdktrace.ReadOnlySpan
	for _, s := range ss {
		if s.Name() == name && (match == nil || match(s)) {
			found = append(found, s)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d matching spans named %q; spans: %q", len(found), name, ss.names())
	}
	return found[0]
}

func withAttr(key, value string) func(sdktrace.ReadOnlySpan) bool {
	return func(s sdktrace.ReadOnlySpan) bool { return attr(s, key) == value }
}

// child returns the only span named name under parent, in parent's trace.
func (ss spans) child(t *testing.T, parent sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	return ss.one(t, name, func(s sdktrace.ReadOnlySpan) bool {
		return s.SpanContext().TraceID() == parent.SpanContext().TraceID() && s.Parent().SpanID() == parent.SpanContext().SpanID()
	})
}

func attr(s sdktrace.ReadOnlySpan, key string) string {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.String()
		}
	}
	return ""
}

func isRoot(t *testing.T, s sdktrace.ReadOnlySpan) {
	t.Helper()
	if s.Parent().IsValid() {
		t.Fatalf("%s has parent %s, want a root span", s.Name(), s.Parent().SpanID())
	}
}

func failed(t *testing.T, s sdktrace.ReadOnlySpan, msg string) {
	t.Helper()
	if s.Status().Code != codes.Error {
		t.Fatalf("%s status = %v, want Error", s.Name(), s.Status())
	}
	if msg == "" {
		return
	}
	for _, ev := range s.Events() {
		for _, kv := range ev.Attributes {
			if ev.Name == "exception" && kv.Key == "exception.message" && kv.Value.AsString() == msg {
				return
			}
		}
	}
	t.Fatalf("%s did not record the error %q: %+v", s.Name(), msg, s.Events())
}

func TestCorrelatedTrace(t *testing.T) {
	e := newEnv(t)
	view := "obs_test.orderView"

	sid, fp := e.deadRender()
	runJobs(t, e.q)
	ws := e.join(sid, fp)
	ws.event(1, "h0")
	if got := ws.event(2, "h1"); !strings.Contains(got, "W6005") {
		t.Fatalf("failing action answered %s", got)
	}
	runJobs(t, e.q)
	if code, _ := e.get("/api/orders/0"); code != 500 {
		t.Fatalf("GET /api/orders/0 = %d", code)
	}
	ss := spans(e.rec.Ended())

	// The dead render: HTTP -> Live mount -> SQL and enqueue -> run -> SQL,
	// all in one trace.
	page := ss.one(t, "GET /page", withAttr("http.response.status_code", "200"))
	isRoot(t, page)
	if page.SpanKind() != trace.SpanKindServer || attr(page, "http.route") != "/page" || attr(page, "http.request.method") != "GET" {
		t.Fatalf("page span: kind %v, attrs %v", page.SpanKind(), page.Attributes())
	}
	mount := ss.child(t, page, "live.mount "+view)
	if attr(mount, "live.view") != view {
		t.Fatalf("mount attrs %v", mount.Attributes())
	}
	if q := ss.child(t, mount, "sql.query"); attr(q, "db.query.text") != "select mount" || q.SpanKind() != trace.SpanKindClient {
		t.Fatalf("mount query: kind %v, attrs %v", q.SpanKind(), q.Attributes())
	}
	mountJob := ss.child(t, ss.child(t, mount, "quiver.enqueue email"), "quiver.run email")
	ss.child(t, mountJob, "sql.exec")

	// An action starts its own trace: event -> SQL and enqueue -> run -> SQL.
	event := ss.one(t, "live.event "+view, withAttr("live.event", "h0"))
	isRoot(t, event)
	if q := ss.child(t, event, "sql.exec"); attr(q, "db.query.text") != "update orders" {
		t.Fatalf("event statement attrs %v", q.Attributes())
	}
	enq := ss.child(t, event, "quiver.enqueue email")
	if enq.SpanKind() != trace.SpanKindProducer || attr(enq, "quiver.job.kind") != "email" {
		t.Fatalf("enqueue: kind %v, attrs %v", enq.SpanKind(), enq.Attributes())
	}
	run := ss.child(t, enq, "quiver.run email")
	if run.SpanKind() != trace.SpanKindConsumer || attr(run, "quiver.job.attempt") != "1" ||
		attr(run, "quiver.job.outcome") != "succeeded" || attr(run, "quiver.job.id") == "" {
		t.Fatalf("run: kind %v, attrs %v", run.SpanKind(), run.Attributes())
	}
	if q := ss.child(t, run, "sql.exec"); attr(q, "db.query.text") != "insert into sent" {
		t.Fatalf("job statement attrs %v", q.Attributes())
	}

	// Failures record their errors on every span they pass through.
	failedEvent := ss.one(t, "live.event "+view, withAttr("live.event", "h1"))
	failed(t, failedEvent, "no such table")
	failed(t, ss.child(t, failedEvent, "sql.exec"), "no such table")
	api := ss.one(t, "GET /api/orders/{id}", nil)
	failed(t, api, "")
	if attr(api, "http.response.status_code") != "500" {
		t.Fatalf("api attrs %v", api.Attributes())
	}
	failed(t, ss.one(t, "sql.exec", func(s sdktrace.ReadOnlySpan) bool {
		return s.Parent().SpanID() == api.SpanContext().SpanID() && attr(s, "db.query.text") == "fail"
	}), "no such table")
}
