package runner

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLineLevel(t *testing.T) {
	for line, want := range map[string]int{
		`time=2026-12-05T10:00:00Z level=WARN msg="slow query"`: 2,
		`{"time":"x","level":"ERROR","msg":"boom"}`:             3,
		`ERROR: cannot connect`:                                 3,
		`[debug] cache miss`:                                    0,
		`fletch dev: rebuilt in 120ms`:                          -1,
		`panic: runtime error`:                                  3,
		`the error was handled`:                                 -1,
	} {
		if got := lineLevel(line); got != want {
			t.Errorf("lineLevel(%q) = %d, want %d", line, got, want)
		}
	}
}

func devTool(t *testing.T, s *devServer, tool, args string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.axHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tools/"+tool, strings.NewReader(args)))
	return rec.Code, rec.Body.String()
}

func TestLogsToolFilters(t *testing.T) {
	s := newDevServer(io.Discard, nil, nil)
	now := time.Now()
	clock := now.Add(-10 * time.Minute)
	s.logs.now = func() time.Time { return clock }
	_, _ = s.logs.Write([]byte("level=ERROR msg=old\n"))
	clock = now.Add(-time.Minute)
	_, _ = s.logs.Write([]byte("level=INFO msg=started\nlevel=WARN msg=slow db=main\nplain line\nlevel=ERROR msg=failed db=main\n"))

	lines := func(args string) []string {
		t.Helper()
		code, body := devTool(t, s, "logs", args)
		var out struct{ Lines []string }
		if code != 200 || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("logs %s: %d %s", args, code, body)
		}
		return out.Lines
	}
	if got := lines(`{}`); len(got) != 5 {
		t.Errorf("all = %q", got)
	}
	if got := lines(`{"level":"warn"}`); !slices.Equal(got, []string{"level=ERROR msg=old", "level=WARN msg=slow db=main", "level=ERROR msg=failed db=main"}) {
		t.Errorf("warn = %q", got)
	}
	if got := lines(`{"since":"5m"}`); len(got) != 4 || got[0] != "level=INFO msg=started" {
		t.Errorf("since 5m = %q", got)
	}
	if got := lines(`{"since":"` + now.Add(-5*time.Minute).Format(time.RFC3339) + `","level":"error","contains":"db="}`); !slices.Equal(got, []string{"level=ERROR msg=failed db=main"}) {
		t.Errorf("combined = %q", got)
	}
	for _, bad := range []string{`{"level":"loud"}`, `{"level":"log"}`, `{"since":"yesterday"}`, `{"since":"-5m"}`} {
		if code, body := devTool(t, s, "logs", bad); code != 400 || !strings.Contains(body, "bad_arguments") {
			t.Errorf("%s: %d %s", bad, code, body)
		}
	}
}

func postLogs(t *testing.T, s *devServer, body string, headers ...string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://localhost:3000"+browserLogsPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec.Code
}

func TestBrowserLogs(t *testing.T) {
	s := newDevServer(io.Discard, nil, nil)
	batch := `[{"kind":"console","level":"log","message":"hello","url":"http://localhost:3000/"},
		{"kind":"error","level":"error","message":"boom","source":"app.js:3:7","stack":"Error: boom\n at x"},
		{"kind":"bogus","level":"shout","message":"normalized"},
		{"kind":"unhandledrejection","level":"error","message":"` + strings.Repeat("x", 5000) + `"}]`
	if code := postLogs(t, s, batch, "Origin", "http://localhost:3000", "Sec-Fetch-Site", "same-origin"); code != 204 {
		t.Fatalf("same-origin post: %d", code)
	}
	for name, code := range map[string]int{
		"cross origin": postLogs(t, s, `[{"message":"evil"}]`, "Origin", "https://evil.example"),
		"cross site":   postLogs(t, s, `[{"message":"evil"}]`, "Sec-Fetch-Site", "cross-site"),
		"not json":     postLogs(t, s, `[{"message":"evil"}]`, "Content-Type", "text/plain"),
		"bad body":     postLogs(t, s, `{"message":"evil"}`),
	} {
		if code < 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, browserLogsPath, nil))
	if rec.Code != 405 {
		t.Errorf("GET: %d", rec.Code)
	}

	entries := func(args string) []browserLog {
		t.Helper()
		code, body := devTool(t, s, "browser_logs", args)
		var out struct{ Entries []browserLog }
		if code != 200 || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("browser_logs %s: %d %s", args, code, body)
		}
		return out.Entries
	}
	all := entries(`{}`)
	if len(all) != 4 || all[0].Level != "info" || all[0].URL != "http://localhost:3000/" || all[1].Source != "app.js:3:7" ||
		all[2].Kind != "console" || all[2].Level != "info" || !strings.HasSuffix(all[3].Message, "…") || len(all[3].Message) > browserTextMax+4 {
		t.Fatalf("entries = %+v", all)
	}
	if errs := entries(`{"level":"error"}`); len(errs) != 2 || errs[0].Message != "boom" {
		t.Fatalf("errors = %+v", errs)
	}
	if got := entries(`{"since":"1h","n":1}`); len(got) != 1 || got[0].Kind != "unhandledrejection" {
		t.Fatalf("n=1 = %+v", got)
	}

	var big strings.Builder
	big.WriteString("[")
	for i := range 60 {
		if i > 0 {
			big.WriteString(",")
		}
		fmt.Fprintf(&big, `{"message":"m%d"}`, i)
	}
	big.WriteString("]")
	for range 10 {
		postLogs(t, s, big.String())
	}
	if got := entries(`{"n":1000}`); len(got) != browserLogMax || got[len(got)-1].Message != "m49" {
		t.Fatalf("ring holds %d, last %q", len(got), got[len(got)-1].Message)
	}
}
