package fletch

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
)

func TestQueryShape(t *testing.T) {
	for in, want := range map[string]string{
		"SELECT * FROM users WHERE id = $1":                  "SELECT * FROM users WHERE id = ?",
		"SELECT * FROM users WHERE id = 42":                  "SELECT * FROM users WHERE id = ?",
		"SELECT *\n  FROM users  WHERE name = 'O''Brien'":    "SELECT * FROM users WHERE name = ?",
		"SELECT * FROM t WHERE id IN ($1, $2, $3)":           "SELECT * FROM t WHERE id IN (?)",
		"SELECT * FROM t WHERE id IN (1,2,3) AND v2 = 1.5":   "SELECT * FROM t WHERE id IN (?) AND v2 = ?",
		"SELECT user_id FROM seats WHERE id = ? LIMIT 10":    "SELECT user_id FROM seats WHERE id = ? LIMIT ?",
		`SELECT "t1"."c" FROM "t1" JOIN t2 ON t2.id = t1.id`: `SELECT "t1"."c" FROM "t1" JOIN t2 ON t2.id = t1.id`,
	} {
		if got := queryShape(in); got != want {
			t.Errorf("queryShape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExplainable(t *testing.T) {
	for _, ok := range []string{
		"SELECT * FROM users WHERE id = $1",
		"  -- list\n  select 1;",
		"WITH x AS (SELECT 1) SELECT * FROM x",
		"SELECT 'delete from users; drop table x' AS note",
		`SELECT "update" FROM t`,
	} {
		if err := explainable(ok); err != nil {
			t.Errorf("explainable(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{
		"",
		"DELETE FROM users",
		"UPDATE users SET name = 'x'",
		"SELECT 1; DELETE FROM users",
		"SELECT * INTO backup FROM users",
		"WITH gone AS (DELETE FROM users RETURNING *) SELECT * FROM gone",
		"/* SELECT */ INSERT INTO users DEFAULT VALUES",
		"PRAGMA writable_schema = 1",
		"EXPLAIN ANALYZE SELECT 1",
	} {
		if err := explainable(bad); err == nil {
			t.Errorf("explainable(%q) allowed", bad)
		}
	}
}

const sampleStack = `goroutine 184 [running]:
runtime/debug.Stack()
	/usr/local/go/src/runtime/debug/stack.go:26 +0x5e
github.com/fletchhq/fletch.Recover.func1.1()
	/src/fletch/fletch.go:1154 +0x8d
panic({0x1, 0x2})
	/usr/local/go/src/runtime/panic.go:785 +0x132
example.com/shop/modules/billing.(*Service).AdjustSeats(...)
	/src/shop/modules/billing/service.go:118 +0x7c
example.com/shop/modules/billing.(*Handlers).PostSeats(0x0)
	/src/shop/modules/billing/handlers.go:64 +0x1a4
github.com/fletchhq/fletch/router.(*Router).ServeHTTP(0x1)
	/src/fletch/router/router.go:211 +0x2d8
net/http.(*conn).serve(0x2)
	/usr/local/go/src/net/http/server.go:2092 +0x5c4`

func TestParseStackMarksAppFrames(t *testing.T) {
	frames := parseStack(sampleStack, "example.com/shop")
	if len(frames) != 4 {
		t.Fatalf("frames = %+v", frames)
	}
	want := []stackFrame{
		{"example.com/shop/modules/billing.(*Service).AdjustSeats", "/src/shop/modules/billing/service.go", 118, true},
		{"example.com/shop/modules/billing.(*Handlers).PostSeats", "/src/shop/modules/billing/handlers.go", 64, true},
		{"github.com/fletchhq/fletch/router.(*Router).ServeHTTP", "/src/fletch/router/router.go", 211, false},
		{"net/http.(*conn).serve", "/usr/local/go/src/net/http/server.go", 2092, false},
	}
	for i := range want {
		if frames[i] != want[i] {
			t.Errorf("frame %d = %+v, want %+v", i, frames[i], want[i])
		}
	}
	if got := parseStack(sampleStack, ""); !got[0].App || got[2].App || got[3].App {
		t.Errorf("without a main module: %+v", got)
	}
}

func TestExceptionsGroupByTypeAndTopAppFrame(t *testing.T) {
	var b exceptionBook
	frames := parseStack(sampleStack, "example.com/shop")
	t0 := time.Unix(100, 0)
	b.record("panic", "runtime.Error", "nil map write", "r1", frames, t0)
	g := b.record("panic", "runtime.Error", "nil map write again", "r2", frames, t0.Add(time.Second))
	if g.Count != 2 || !g.FirstSeen.Equal(t0) || !g.LastSeen.Equal(t0.Add(time.Second)) || strings.Join(g.RequestIDs, ",") != "r1,r2" {
		t.Fatalf("group = %+v", g)
	}
	if g.Location != "example.com/shop/modules/billing.(*Service).AdjustSeats service.go:118" {
		t.Errorf("location = %q", g.Location)
	}
	other := append([]stackFrame(nil), frames[1:]...)
	b.record("panic", "runtime.Error", "nil map write", "r3", other, t0)
	b.record("error", "*errors.errorString", "user 42 not found", "r4", nil, t0)
	e := b.record("error", "*errors.errorString", "user 7 not found", "r5", nil, t0)
	if e.Count != 2 {
		t.Errorf("errors that differ in digits did not group: %+v", e)
	}
	if n := len(b.list()); n != 3 {
		t.Fatalf("groups = %d, want 3", n)
	}
	if got := b.forRequest("r3"); got == nil || got.Location == g.Location {
		t.Errorf("forRequest(r3) = %+v", got)
	}
}

func TestObserveCacheKeepsAppender(t *testing.T) {
	if _, ok := ObserveCache(cache.Memory()).(cache.Appender); !ok {
		t.Error("an Appender cache lost AppendGet")
	}
	if _, ok := ObserveCache(cache.SQLite(nil)).(cache.Appender); ok {
		t.Error("a cache without AppendGet gained it")
	}
	if got := ObserveCache(cache.Memory()).Describe().Provider; got != cache.Memory().Describe().Provider {
		t.Errorf("Describe = %q", got)
	}
}

type tPage struct{}

func (tPage) Render(_ context.Context, w io.Writer) error {
	_, err := io.WriteString(w, "<p>page</p>")
	return err
}

type tIn struct{ router.Public }

func (*tIn) Bind(*router.Ctx) error { return nil }

func TestRequestTimelineCorrelatesWatchers(t *testing.T) {
	clearDevEnv(t)
	ctx := context.Background()
	ndb := nock.Wrap(openTestDB(t, "timeline.db"), nock.SQLite)
	for _, stmt := range []string{"CREATE TABLE seats (id INTEGER PRIMARY KEY, user_id INTEGER)", "INSERT INTO seats (user_id) VALUES (10), (11), (12)"} {
		if _, err := ndb.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	defer upstream.Close()
	client := WrapHTTPClient(upstream.Client())

	var a *App
	a = New(WithNock(ndb), WithoutQueueWorker(), WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/seats", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := req.Context()
			for id := 1; id <= 3; id++ {
				rows, err := ndb.QueryContext(ctx, "SELECT user_id FROM seats WHERE id = ?", id)
				if err != nil {
					t.Error(err)
					return
				}
				rows.Close()
			}
			_, _, _ = a.Cache().Get(ctx, "seats:1")
			out, _ := http.NewRequestWithContext(ctx, http.MethodPost, upstream.URL+"/v1/charge?api_key=sekrit", nil)
			if res, err := client.Do(out); err == nil {
				res.Body.Close()
			}
			_ = a.Mailer().Send(ctx, mail.Message{From: "app@example.com", To: []string{"ada@example.com"}, Subject: "Seats changed", Text: "x"})
			if _, err := quiver.Enqueue(ctx, a.Quiver(), welcomeEmail{}); err != nil {
				t.Error(err)
			}
			a.GateObserver().ObserveDecision(ctx, "u1", "seat:edit", "seat *billing.Seat", false, "rbac: forbidden")
			slog.InfoContext(ctx, "seats listed")
			DumpCtx(ctx, "dumped")
			w.WriteHeader(http.StatusOK)
		}))
		router.GetHTML(r, "", "/page", func(*router.Ctx, *tIn) (router.Renderer, error) { return tPage{}, nil })
		r.Handle(http.MethodGet, "/boom", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("kaboom") }))
		router.GetJSON(r, "", "/fail", func(*router.Ctx, *tIn) (string, error) { return "", errors.New("ledger 42 unavailable") })
	}))
	s := newDashServer(t, a)
	defer ndb.AddObserver(a.NockObserver())()
	defer observeOutbox(a.Mailer())()
	srv := httptest.NewServer(devRequestLog(a.Handler(), s.ring, nil))
	defer srv.Close()
	for _, p := range []string{"/seats", "/page", "/boom", "/boom", "/fail"} {
		res, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}

	var rd requestDetail
	s.json(http.MethodGet, "/api/requests/1", nil, 200, &rd)
	kinds := map[string]int{}
	for _, it := range rd.Timeline {
		kinds[it.Kind]++
		if it.Kind == spanHTTP && (!strings.Contains(it.Label, "api_key=%5BREDACTED%5D") || it.Status != "202") {
			t.Errorf("http item = %+v", it)
		}
	}
	for kind, n := range map[string]int{"query": 3, spanCache: 1, spanHTTP: 1, spanMail: 1, spanJob: 1, spanGate: 1, "log": 1, "dump": 1} {
		if kinds[kind] < n {
			t.Errorf("timeline has %d %s items, want %d: %+v", kinds[kind], kind, n, kinds)
		}
	}
	if len(rd.QueryGroups) != 1 || rd.QueryGroups[0].Count != 3 || !rd.QueryGroups[0].Duplicate || rd.QueryGroups[0].Shape != "SELECT user_id FROM seats WHERE id = ?" {
		t.Errorf("query groups = %+v", rd.QueryGroups)
	}
	if rd.QueryCount != 3 || len(rd.Queries) != 3 {
		t.Errorf("query count %d, statements %d, want 3 and 3", rd.QueryCount, len(rd.Queries))
	}
	if rd.Breakdown.Queries != 3 || rd.Breakdown.QueryMS <= 0 || rd.SlowMS != 100 {
		t.Errorf("breakdown = %+v, slow %v", rd.Breakdown, rd.SlowMS)
	}

	var page requestDetail
	s.json(http.MethodGet, "/api/requests/2", nil, 200, &page)
	if len(page.Spans) != 1 || page.Spans[0].Kind != spanRender || page.Spans[0].Label != "fletch.tPage" || page.Breakdown.RenderMS < 0 {
		t.Errorf("page spans = %+v", page.Spans)
	}

	var ins struct {
		SlowMS     float64    `json:"slow_ms"`
		Duplicates []nPlusOne `json:"duplicates"`
	}
	s.json(http.MethodGet, "/api/query-insights", nil, 200, &ins)
	if ins.SlowMS != 100 || len(ins.Duplicates) != 1 || ins.Duplicates[0].Group.Count != 3 || ins.Duplicates[0].RequestID != rd.RequestID {
		t.Errorf("insights = %+v", ins)
	}

	var plan struct{ Plan []string }
	s.json(http.MethodPost, "/api/queries/explain", map[string]int64{"id": rd.Queries[0].ID}, 200, &plan)
	if len(plan.Plan) == 0 || !strings.Contains(strings.ToUpper(strings.Join(plan.Plan, " ")), "SEATS") {
		t.Errorf("plan = %v", plan.Plan)
	}
	s.json(http.MethodPost, "/api/queries/explain", map[string]int64{"id": 99999}, 404, nil)
	if code, _, _ := s.do(http.MethodPost, "/api/queries/explain", map[string]int64{"id": rd.Queries[0].ID}, http.Header{"Origin": {"https://evil.example"}}); code != http.StatusForbidden {
		t.Errorf("cross-site explain = %d", code)
	}

	var ex struct{ Groups []exceptionGroup }
	s.json(http.MethodGet, "/api/exceptions", nil, 200, &ex)
	bySource := map[string]exceptionGroup{}
	for _, g := range ex.Groups {
		bySource[g.Source] = g
	}
	if p := bySource["panic"]; p.Count != 2 || p.Type != "string" || p.Message != "kaboom" || len(p.RequestIDs) != 2 || len(p.Frames) == 0 {
		t.Errorf("panic group = %+v", p)
	}
	if e := bySource["error"]; e.Count != 1 || e.Type != "*errors.errorString" || len(e.RequestIDs) != 1 {
		t.Errorf("error group = %+v", e)
	}
	var boom requestDetail
	s.json(http.MethodGet, "/api/requests/3", nil, 200, &boom)
	if boom.Exception == nil || boom.Exception.Fingerprint != bySource["panic"].Fingerprint || len(boom.Frames) == 0 {
		t.Errorf("request 3 exception = %+v, frames %d", boom.Exception, len(boom.Frames))
	}
	s.json(http.MethodPost, "/api/exceptions/clear", nil, 200, nil)
	s.json(http.MethodGet, "/api/exceptions", nil, 200, &ex)
	if len(ex.Groups) != 0 {
		t.Errorf("exceptions not cleared: %+v", ex.Groups)
	}
}

func TestScheduleRunHistory(t *testing.T) {
	clearDevEnv(t)
	s := newDashServer(t, cliApp())
	o := devJobObserver{}
	_, end := o.StartJob(context.Background(), &quiver.RawJob{ID: "j1", Kind: "reports.monthly", Attempt: 1, Meta: map[string]string{quiver.ScheduleMetaKey: "monthly"}})
	end(errors.New("rate limited"))
	_, end = o.StartJob(context.Background(), &quiver.RawJob{ID: "j2", Kind: "plain"})
	end(nil)
	var out struct{ Runs []scheduleRun }
	s.json(http.MethodGet, "/api/schedule-runs", nil, 200, &out)
	if len(out.Runs) != 1 || out.Runs[0].Name != "monthly" || out.Runs[0].JobID != "j1" || out.Runs[0].Status != "error" || out.Runs[0].Error != "rate limited" {
		t.Fatalf("runs = %+v", out.Runs)
	}
}
