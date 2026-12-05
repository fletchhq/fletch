package fletch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
)

type pingJob struct{}

func (pingJob) Kind() string { return "ping" }

// withDevAX builds apps as a fletchdev build does for the test.
func withDevAX(t *testing.T) {
	t.Helper()

	prevAX, prevLive := devAX, devLive
	devAX, devLive = mountDevAX, &liveSessions{}
	t.Cleanup(func() { devAX, devLive = prevAX, prevLive })
}

func callAX(app *App, tool, args, remote, ct string) (int, string) {
	req := httptest.NewRequest(http.MethodPost, "/_fletch/ax/"+tool, strings.NewReader(args))
	req.RemoteAddr = remote
	req.Host = "127.0.0.1:3001"
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK && rec.Header().Get("Content-Type") != "application/json" {
		return 0, "content type " + rec.Header().Get("Content-Type")
	}
	return rec.Code, rec.Body.String()
}

func TestDevAXTools(t *testing.T) {
	withDevAX(t)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE n (v INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for i := range 250 {
		_, _ = db.Exec(`INSERT INTO n VALUES (?)`, i)
	}
	app := New(WithDB(db.DB), WithRoutes(func(r *router.Router) {
		MountLive(r, "page", "/page", func() live.Component { return &dbView{} })
		r.Handle(http.MethodPost, "/{rest...}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html>catch-all</html>")
		}))
	}))
	const local = "127.0.0.1:5555"
	const js = "application/json"

	code, body := callAX(app, "query", `{"sql":"SELECT v, 'x' AS s FROM n ORDER BY v"}`, local, js)
	var q QueryResult
	if code != 200 || json.Unmarshal([]byte(body), &q) != nil || len(q.Rows) != queryRowLimit || !q.Truncated ||
		!q.ReadOnly || strings.Join(q.Columns, ",") != "v,s" || q.Rows[199][0] != float64(199) || q.Rows[0][1] != "x" {
		t.Fatalf("query: %d %.300s", code, body)
	}
	if code, body := callAX(app, "query", `{"sql":"INSERT INTO n VALUES (1)"}`, local, js); code != 400 || !strings.Contains(body, `"query_failed"`) {
		t.Fatalf("a write through query: %d %s", code, body)
	}
	var n int
	_ = db.QueryRow(`SELECT count(*) FROM n`).Scan(&n)
	if n != 250 {
		t.Fatalf("query wrote: %d rows", n)
	}
	if code, body := callAX(app, "query", `{"sql":"SELECT 1"}`, "192.0.2.1:5555", js); code != 403 {
		t.Fatalf("query from a remote address: %d %s", code, body)
	}
	if code, _ := callAX(app, "query", `{"sql":"SELECT 1"}`, local, "text/plain"); code != 415 {
		t.Fatalf("query without a JSON body: %d", code)
	}

	if _, err := quiver.Enqueue(context.Background(), app.Quiver(), pingJob{}); err != nil {
		t.Fatal(err)
	}
	code, body = callAX(app, "jobs", `{}`, local, js)
	var j JobsResult
	if code != 200 || json.Unmarshal([]byte(body), &j) != nil || j.Provider != "quiver.sqlite" || j.Settings["jobs_table"] == "" ||
		j.Summary == nil || j.Summary.Pending != 1 || j.Summary.Schedules == nil {
		t.Fatalf("jobs: %d %s", code, body)
	}

	code, body = callAX(app, "live_state", `{}`, local, js)
	if code != 200 || body != `{"sessions":[]}`+"\n" {
		t.Fatalf("live_state with no sessions: %d %s", code, body)
	}
	if rec := get(app, "/page"); rec.Code != 200 {
		t.Fatalf("GET /page: %d", rec.Code)
	}
	code, body = callAX(app, "live_state", `{}`, local, js)
	var ls struct {
		Sessions []LiveSessionInfo `json:"sessions"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &ls) != nil || len(ls.Sessions) != 1 ||
		ls.Sessions[0].Path != "/page" || !strings.HasSuffix(ls.Sessions[0].View, ".dbView") {
		t.Fatalf("live_state: %d %s", code, body)
	}
	if code, body := callAX(app, "live_state", `{"session":"nope"}`, local, js); code != 400 || !strings.Contains(body, "unknown_session") {
		t.Fatalf("live_state of an unknown session: %d %s", code, body)
	}
}

func TestDevAXIsOffWithoutTheTag(t *testing.T) {
	if devAX != nil {
		t.Skip("built with the fletchdev tag")
	}
	if code, _ := callAX(New(), "query", `{"sql":"SELECT 1"}`, "127.0.0.1:1", "application/json"); code == 200 {
		t.Fatal("runtime AX tools are mounted in a build without the fletchdev tag")
	}
}

func TestDevAXRefusesRebindingBrowsersAndProxies(t *testing.T) {
	withDevAX(t)
	app := New()
	call := func(edit func(*http.Request)) int {
		req := httptest.NewRequest(http.MethodPost, "/_fletch/ax/live_state", strings.NewReader(`{}`))
		req.RemoteAddr = "127.0.0.1:5555"
		req.Host = "127.0.0.1:3000"
		req.Header.Set("Content-Type", "application/json")
		edit(req)
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	for _, host := range []string{"127.0.0.1:3000", "localhost:3000", "[::1]:3000", "localhost", "127.0.0.2"} {
		if code := call(func(r *http.Request) { r.Host = host }); code != 200 {
			t.Fatalf("loopback Host %q: %d", host, code)
		}
	}
	if code := call(func(r *http.Request) { r.RemoteAddr = "[::1]:5555" }); code != 200 {
		t.Fatalf("IPv6 loopback caller: %d", code)
	}
	for name, edit := range map[string]func(*http.Request){
		"remote caller":         func(r *http.Request) { r.RemoteAddr = "192.0.2.1:5555" },
		"rebound Host":          func(r *http.Request) { r.Host = "evil.example:3000" },
		"LAN Host":              func(r *http.Request) { r.Host = "192.168.1.20:3000" },
		"localhost suffix Host": func(r *http.Request) { r.Host = "localhost.evil.example" },
		"empty Host":            func(r *http.Request) { r.Host = "" },
		"browser Origin":        func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:3000") },
		"null Origin":           func(r *http.Request) { r.Header.Set("Origin", "null") },
		"fetch metadata":        func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") },
		"X-Forwarded-For":       func(r *http.Request) { r.Header.Set("X-Forwarded-For", "203.0.113.9") },
		"Forwarded":             func(r *http.Request) { r.Header.Set("Forwarded", "for=203.0.113.9") },
		"X-Real-IP":             func(r *http.Request) { r.Header.Set("X-Real-IP", "203.0.113.9") },
		"X-Forwarded-Host":      func(r *http.Request) { r.Header.Set("X-Forwarded-Host", "app.example") },
	} {
		if code := call(edit); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, code)
		}
	}
}
