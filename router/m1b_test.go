package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type emptyIn struct{ Public }

func (in *emptyIn) Bind(c *Ctx) error { return BindStruct(c, in) }

type nIn struct {
	Public
	N int `path:"n"`
}

func (in *nIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestProblemJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	err := WriteProblem(rec, Problem{
		Type: "https://example.com/probs/out-of-credit", Title: "Out of credit", Status: 403,
		Detail: "balance is 30", Instance: "/accounts/12", Extensions: map[string]any{"balance": 30, "status": "ignored"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != 403 || rec.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("%d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["title"] != "Out of credit" || got["status"] != float64(403) || got["balance"] != float64(30) || got["instance"] != "/accounts/12" || got["type"] != "https://example.com/probs/out-of-credit" {
		t.Fatalf("%v", got)
	}
}

func TestProblemDefaults(t *testing.T) {
	rec := httptest.NewRecorder()
	r := New()
	r.Handle("GET", "/x", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = WriteProblem(w, NewProblem(0, ""))
	}))
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != 500 || strings.TrimSpace(rec.Body.String()) != `{"status":500,"title":"Internal Server Error"}` {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	p := Problem{Type: "about:blank", Status: 404, Detail: "no such user"}
	if b, _ := json.Marshal(p); strings.Contains(string(b), "about:blank") {
		t.Fatalf("about:blank should be omitted: %s", b)
	}
	if p.Error() != "Not Found: no such user" || p.HTTPStatus() != 404 {
		t.Fatalf("%q %d", p.Error(), p.HTTPStatus())
	}
}

func TestProblemFromTypedHandlerViaCtx(t *testing.T) {
	r := New()
	r.Handle("GET", "/p", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c := detachedCtx(req)
		c.w = w
		_ = c.Problem(NewProblem(409, "conflict"))
	}))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/p", nil))
	if rec.Code != 409 || rec.Header().Get("Content-Type") != ProblemContentType {
		t.Fatalf("%d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func acceptReq(h string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	if h != "" {
		r.Header.Set("Accept", h)
	}
	return r
}

func TestAccepts(t *testing.T) {
	cases := []struct {
		accept string
		offers []string
		want   string
	}{
		{"", []string{"application/json", "text/html"}, "application/json"},
		{"text/html", []string{"application/json", "text/html"}, "text/html"},
		{"text/html, application/json;q=0.5", []string{"application/json", "text/html"}, "text/html"},
		{"application/json;q=0.2, text/html;q=0.9", []string{"application/json", "text/html"}, "text/html"},
		{"*/*", []string{"application/json", "text/html"}, "application/json"},
		{"text/*", []string{"application/json", "text/html"}, "text/html"},
		{"text/*, text/html;q=0", []string{"text/html", "text/plain"}, "text/plain"},
		{"image/png", []string{"application/json"}, ""},
		{"application/json;q=0", []string{"application/json"}, ""},
		{"garbage, application/json", []string{"application/json"}, "application/json"},
		{"application/json;q=bad, text/plain", []string{"application/json", "text/plain"}, "text/plain"},
		{"*/*;q=0.1, application/xml", []string{"application/json", "application/xml"}, "application/xml"},
	}
	for _, tc := range cases {
		if got := Accepts(acceptReq(tc.accept), tc.offers...); got != tc.want {
			t.Errorf("Accept %q offers %v: got %q want %q", tc.accept, tc.offers, got, tc.want)
		}
	}
	if Accepts(acceptReq("*/*")) != "" {
		t.Error("no offers should give \"\"")
	}
}

func TestNegotiate(t *testing.T) {
	say := func(s string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, s) })
	}
	offers := []Offer{{"application/json", say("json")}, {"text/csv", say("csv")}}
	rec := httptest.NewRecorder()
	Negotiate(rec, acceptReq("text/csv"), offers...)
	if rec.Body.String() != "csv" || rec.Header().Get("Vary") != "Accept" {
		t.Fatalf("%q vary %q", rec.Body, rec.Header().Get("Vary"))
	}
	rec = httptest.NewRecorder()
	Negotiate(rec, acceptReq("text/xml"), offers...)
	if rec.Code != 406 || rec.Header().Get("Content-Type") != ProblemContentType || !strings.Contains(rec.Body.String(), "application/json, text/csv") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func remoteAfter(t *testing.T, proxies []string, remote string, xff ...string) string {
	t.Helper()
	var got string
	h := TrustedProxies(proxies...)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.RemoteAddr }))
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = remote
	for _, v := range xff {
		req.Header.Add("X-Forwarded-For", v)
	}
	h.ServeHTTP(httptest.NewRecorder(), req)
	return got
}

func TestTrustedProxies(t *testing.T) {
	trust := []string{"10.0.0.0/8", "192.168.1.5", "fd00::/8"}
	cases := []struct {
		name   string
		remote string
		xff    []string
		want   string
	}{
		{"untrusted peer cannot spoof", "203.0.113.9:1234", []string{"1.2.3.4"}, "203.0.113.9:1234"},
		{"trusted peer, one hop", "10.0.0.1:80", []string{"198.51.100.7"}, "198.51.100.7:0"},
		{"right to left skips trusted hops", "10.0.0.1:80", []string{"198.51.100.7, 10.1.1.1, 192.168.1.5"}, "198.51.100.7:0"},
		{"client-supplied prefix is ignored", "10.0.0.1:80", []string{"6.6.6.6, 198.51.100.7"}, "198.51.100.7:0"},
		{"multiple header lines", "10.0.0.1:80", []string{"6.6.6.6", "198.51.100.7"}, "198.51.100.7:0"},
		{"all trusted uses leftmost", "10.0.0.1:80", []string{"10.2.2.2, 10.3.3.3"}, "10.2.2.2:0"},
		{"no header", "10.0.0.1:80", nil, "10.0.0.1:80"},
		{"garbage entry leaves peer", "10.0.0.1:80", []string{"198.51.100.7, not-an-ip"}, "10.0.0.1:80"},
		{"ipv6 client", "10.0.0.1:80", []string{"2001:db8::1"}, "[2001:db8::1]:0"},
		{"ipv6 trusted peer", "[fd00::1]:80", []string{"198.51.100.7"}, "198.51.100.7:0"},
		{"v4-mapped peer", "[::ffff:10.0.0.1]:80", []string{"198.51.100.7"}, "198.51.100.7:0"},
	}
	for _, tc := range cases {
		if got := remoteAfter(t, trust, tc.remote, tc.xff...); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	defer func() {
		if recover() == nil {
			t.Fatal("bad CIDR should panic")
		}
	}()
	TrustedProxies("10.0.0.0/33")
}

func TestTrustedProxiesDoesNotMutateOriginalRequest(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.1:80"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	TrustedProxies("10.0.0.0/8")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(httptest.NewRecorder(), req)
	if req.RemoteAddr != "10.0.0.1:80" {
		t.Fatalf("caller's request was mutated: %s", req.RemoteAddr)
	}
}

func TestErrorReporter(t *testing.T) {
	var mu sync.Mutex
	var got []error
	boom := errors.New("db down")
	r := New(WithErrorReporter(func(ctx context.Context, err error) {
		mu.Lock()
		got = append(got, err)
		mu.Unlock()
	}))
	GetJSON(r, "", "/boom", func(c *Ctx, in *emptyIn) (taskOut, error) { return taskOut{}, boom })
	GetJSON(r, "", "/teapot", func(c *Ctx, in *emptyIn) (taskOut, error) {
		return taskOut{}, &StatusError{Status: 418, Message: "teapot"}
	})
	GetJSON(r, "", "/wrapped", func(c *Ctx, in *emptyIn) (taskOut, error) {
		return taskOut{}, &StatusError{Status: 502, Message: "upstream", Err: boom}
	})
	GetJSON(r, "", "/deny", func(c *Ctx, in *denyInput) (taskOut, error) { return taskOut{}, nil })
	GetJSON(r, "", "/bad/{n}", func(c *Ctx, in *nIn) (taskOut, error) { return taskOut{}, nil })
	GetText(r, "", "/text", func(c *Ctx, in *emptyIn) (string, error) { return "", boom })
	GetJSON(r, "", "/ok", func(c *Ctx, in *emptyIn) (taskOut, error) { return taskOut{}, nil })
	GetJSON(r, "", "/unencodable", func(c *Ctx, in *emptyIn) (func(), error) { return func() {}, nil })

	if rec := do(r, "GET", "/boom"); rec.Code != 500 || strings.Contains(rec.Body.String(), "db down") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	do(r, "GET", "/teapot")
	do(r, "GET", "/wrapped")
	do(r, "GET", "/deny?name=x")
	do(r, "GET", "/bad/xyz")
	do(r, "GET", "/text")
	do(r, "GET", "/ok")
	do(r, "GET", "/unencodable")
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("reported %d errors: %v", len(got), got)
	}
	if !errors.Is(got[0], boom) || !errors.Is(got[1], boom) || !errors.Is(got[2], boom) {
		t.Fatalf("errors lost their cause: %v", got)
	}
}

func TestErrorReporterPanicIsContained(t *testing.T) {
	r := New(WithErrorReporter(func(context.Context, error) { panic("reporter bug") }))
	GetJSON(r, "", "/boom", func(c *Ctx, in *emptyIn) (taskOut, error) { return taskOut{}, errors.New("x") })
	if rec := do(r, "GET", "/boom"); rec.Code != 500 {
		t.Fatalf("status %d", rec.Code)
	}
}

type logLine map[string]any

func runAccessLog(t *testing.T, wrapOutside bool, req *http.Request, handler http.HandlerFunc) (logLine, *httptest.ResponseRecorder) {
	t.Helper()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	r := New()
	var h http.Handler = r
	if wrapOutside {
		h = AccessLog(logger)(r)
	} else {
		r.Use(RequestID(), AccessLog(logger))
	}
	r.Handle("GET", "/users/{id}", handler)
	r.Handle("POST", "/users/{id}", handler)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var line logLine
	if buf.Len() == 0 {
		return nil, rec
	}
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("%v: %s", err, buf.String())
	}
	return line, rec
}

func TestAccessLogLogsPatternNeverPathOrQuery(t *testing.T) {
	req := httptest.NewRequest("GET", "/users/4242?token=s3cret&email=a@b.com", nil)
	line, rec := runAccessLog(t, false, req, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello") })
	if line["route"] != "/users/{id}" || line["method"] != "GET" || line["status"] != float64(200) || line["bytes"] != float64(5) {
		t.Fatalf("%v", line)
	}
	for k, v := range line {
		if s, ok := v.(string); ok && (strings.Contains(s, "4242") || strings.Contains(s, "s3cret") || strings.Contains(s, "a@b.com")) {
			t.Fatalf("field %s leaks the raw path or query: %q", k, s)
		}
	}
	if line["request_id"] == nil || line["request_id"] != rec.Header().Get("X-Request-Id") || line["request_id"] == "" {
		t.Fatalf("request id %v vs %q", line["request_id"], rec.Header().Get("X-Request-Id"))
	}
	if _, ok := line["duration"]; !ok || line["level"] != "INFO" {
		t.Fatalf("%v", line)
	}
}

func TestAccessLogWrappedOutsideRouter(t *testing.T) {
	req := httptest.NewRequest("GET", "/users/9", nil)
	req.Header.Set("X-Request-Id", "abc-123")
	line, _ := runAccessLog(t, true, req, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	if line["route"] != "/users/{id}" || line["status"] != float64(404) || line["level"] != "WARN" || line["request_id"] != "abc-123" {
		t.Fatalf("%v", line)
	}
	req = httptest.NewRequest("GET", "/nowhere/secret-id", nil)
	line, _ = runAccessLog(t, true, req, nil)
	if line["route"] != "unmatched" || line["status"] != float64(404) {
		t.Fatalf("%v", line)
	}
}

func TestAccessLogServerErrorAndPanic(t *testing.T) {
	line, _ := runAccessLog(t, false, httptest.NewRequest("POST", "/users/1", nil), func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	if line["level"] != "ERROR" || line["status"] != float64(503) {
		t.Fatalf("%v", line)
	}
	var buf bytes.Buffer
	r := New()
	r.Use(AccessLog(slog.New(slog.NewJSONHandler(&buf, nil))))
	r.Handle("GET", "/p", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("x") }))
	func() {
		defer func() { _ = recover() }()
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/p", nil))
	}()
	if !strings.Contains(buf.String(), `"status":500`) {
		t.Fatalf("panic not logged as 500: %s", buf.String())
	}
}

func TestRequestIDRejectsBadIncomingValue(t *testing.T) {
	for _, in := range []string{"", "has space", strings.Repeat("a", 129), "bad\x01"} {
		var seen string
		h := RequestID()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = RequestIDFromContext(r.Context()) }))
		req := httptest.NewRequest("GET", "/", nil)
		req.Header["X-Request-Id"] = []string{in}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if seen == in || len(seen) != 24 || rec.Header().Get("X-Request-Id") != seen {
			t.Errorf("incoming %q: got %q", in, seen)
		}
	}
}

func TestSSEStreamsEventsAndHeartbeats(t *testing.T) {
	r := New()
	r.Handle("GET", "/events", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c := detachedCtx(req)
		c.w = w
		err := SSE(c, func(ctx context.Context, s *SSEStream) error {
			if s.LastEventID() != "7" {
				t.Errorf("Last-Event-ID %q", s.LastEventID())
			}
			_ = s.Send(Event{ID: "8", Event: "tick", Data: "line1\nline2", Retry: 3 * time.Second})
			_ = s.Send(Event{Data: "plain"})
			time.Sleep(60 * time.Millisecond)
			return nil
		}, SSEHeartbeat(20*time.Millisecond))
		if err != nil {
			t.Error(err)
		}
	}))
	srv := httptest.NewServer(r)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/events", nil)
	req.Header.Set("Last-Event-ID", "7")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	body := string(b)
	if resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("headers %v", resp.Header)
	}
	if !strings.HasPrefix(body, "id: 8\nevent: tick\nretry: 3000\ndata: line1\ndata: line2\n\ndata: plain\n\n") {
		t.Fatalf("body %q", body)
	}
	if !strings.Contains(body, ": keep-alive\n\n") {
		t.Fatalf("no heartbeat in %q", body)
	}
}

func TestSSEClientDisconnectCancelsContext(t *testing.T) {
	done := make(chan error, 1)
	r := New()
	r.Handle("GET", "/events", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c := detachedCtx(req)
		c.w = w
		done <- SSE(c, func(ctx context.Context, s *SSEStream) error {
			_ = s.Send(Event{Data: "hi"})
			<-ctx.Done()
			return ctx.Err()
		}, SSEHeartbeat(0))
	}))
	srv := httptest.NewServer(r)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	_, _ = resp.Body.Read(buf)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("disconnect should not be an error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SSE did not notice the disconnect")
	}
}

func TestSSEShutdownContextEndsStream(t *testing.T) {
	shutdown, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	r := New()
	r.Handle("GET", "/events", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c := detachedCtx(req)
		c.w = w
		done <- SSE(c, func(ctx context.Context, s *SSEStream) error {
			_ = s.Send(Event{Data: "hi"})
			<-ctx.Done()
			return ctx.Err()
		}, SSEShutdown(shutdown))
	}))
	srv := httptest.NewServer(r)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	stop()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("shutdown should end the stream cleanly: %v", err)
	}
}

func TestSSEPropagatesHandlerErrorAndRejectsBadFields(t *testing.T) {
	boom := errors.New("boom")
	var sendErr error
	var got error
	r := New()
	r.Handle("GET", "/e", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c := detachedCtx(req)
		c.w = w
		got = SSE(c, func(ctx context.Context, s *SSEStream) error {
			sendErr = s.Send(Event{Event: "a\nb"})
			return boom
		}, SSEHeartbeat(0))
	}))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/e", nil))
	if !errors.Is(got, boom) || !errors.Is(sendErr, ErrSSEInvalidEvent) {
		t.Fatalf("got %v, send %v", got, sendErr)
	}
}

type noFlushWriter struct{ h http.Header }

func (w noFlushWriter) Header() http.Header         { return w.h }
func (w noFlushWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w noFlushWriter) WriteHeader(int)             {}

func TestSSEUnsupportedWriter(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	c := detachedCtx(req)
	c.w = noFlushWriter{http.Header{}}
	err := SSE(c, func(context.Context, *SSEStream) error { t.Error("fn must not run"); return nil })
	if !errors.Is(err, ErrSSEUnsupported) {
		t.Fatalf("err = %v", err)
	}
}

func cacheServe(t *testing.T, p CachePolicy, h http.HandlerFunc, method string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/", nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	Cache(p)(h).ServeHTTP(rec, req)
	return rec
}

func TestCachePolicyString(t *testing.T) {
	cases := []struct {
		p    CachePolicy
		want string
	}{
		{CachePolicy{Public: true, MaxAge: time.Hour, SMaxAge: 2 * time.Hour, Immutable: true}, "public, max-age=3600, s-maxage=7200, immutable"},
		{CachePolicy{Private: true, NoCache: true, MustRevalidate: true}, "no-cache, private, must-revalidate"},
		{CachePolicy{NoStore: true}, "no-store"},
		{CachePolicy{Public: true, MaxAge: time.Minute, StaleWhileRevalidate: 30 * time.Second, StaleIfError: time.Hour}, "public, max-age=60, stale-while-revalidate=30, stale-if-error=3600"},
		{CachePolicy{Public: true, Private: true}, "private"},
		{CachePolicy{}, ""},
	}
	for _, tc := range cases {
		if got := tc.p.String(); got != tc.want {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}

func TestCacheETagAnd304(t *testing.T) {
	body := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "hello world")
	})
	p := CachePolicy{Public: true, MaxAge: time.Minute}
	first := cacheServe(t, p, body, "GET")
	tag := first.Header().Get("ETag")
	if first.Code != 200 || first.Body.String() != "hello world" || tag == "" || strings.HasPrefix(tag, "W/") || first.Header().Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("%d %q %v", first.Code, first.Body, first.Header())
	}
	if tag != ETagOf([]byte("hello world"), false) || first.Header().Get("Content-Length") != "11" {
		t.Fatalf("tag %q len %q", tag, first.Header().Get("Content-Length"))
	}
	for _, inm := range []string{tag, "W/" + tag, `"nope", ` + tag, "*"} {
		rec := cacheServe(t, p, body, "GET", "If-None-Match", inm)
		if rec.Code != 304 || rec.Body.Len() != 0 || rec.Header().Get("ETag") != tag || rec.Header().Get("Cache-Control") != "public, max-age=60" || rec.Header().Get("Content-Type") != "" {
			t.Errorf("If-None-Match %q: %d %q %v", inm, rec.Code, rec.Body, rec.Header())
		}
	}
	if rec := cacheServe(t, p, body, "GET", "If-None-Match", `"other"`); rec.Code != 200 || rec.Body.String() != "hello world" {
		t.Fatalf("mismatch: %d", rec.Code)
	}
	if rec := cacheServe(t, p, body, "HEAD"); rec.Code != 200 || rec.Body.Len() != 0 || rec.Header().Get("ETag") != tag {
		t.Fatalf("HEAD: %d %q", rec.Code, rec.Body)
	}
}

func TestCacheWeakAndHandlerETagAndOff(t *testing.T) {
	body := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "x") })
	if tag := cacheServe(t, CachePolicy{ETag: ETagWeak}, body, "GET").Header().Get("ETag"); !strings.HasPrefix(tag, `W/"`) {
		t.Fatalf("weak tag %q", tag)
	}
	own := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v42"`)
		_, _ = io.WriteString(w, "x")
	})
	rec := cacheServe(t, CachePolicy{}, own, "GET", "If-None-Match", `"v42"`)
	if rec.Code != 304 || rec.Header().Get("ETag") != `"v42"` {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	rec = cacheServe(t, CachePolicy{ETag: ETagOff, Public: true, MaxAge: time.Second}, body, "GET", "If-None-Match", "*")
	if rec.Code != 200 || rec.Header().Get("ETag") != "" || rec.Header().Get("Cache-Control") != "public, max-age=1" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}

func TestCacheLeavesOtherMethodsStatusesAndBigBodiesAlone(t *testing.T) {
	p := CachePolicy{Public: true, MaxAge: time.Minute, BodyLimit: 8}
	rec := cacheServe(t, p, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "posted") }, "POST")
	if rec.Header().Get("Cache-Control") != "" || rec.Header().Get("ETag") != "" {
		t.Fatalf("POST was touched: %v", rec.Header())
	}
	rec = cacheServe(t, p, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "nope", 404) }, "GET")
	if rec.Code != 404 || rec.Header().Get("Cache-Control") != "" || rec.Header().Get("ETag") != "" {
		t.Fatalf("404 was touched: %d %v", rec.Code, rec.Header())
	}
	big := strings.Repeat("a", 20)
	rec = cacheServe(t, p, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, big[:5])
		_, _ = io.WriteString(w, big[5:])
	}, "GET", "If-None-Match", "*")
	if rec.Code != 200 || rec.Body.String() != big || rec.Header().Get("ETag") != "" || rec.Header().Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("big body: %d %q %v", rec.Code, rec.Body, rec.Header())
	}
	rec = cacheServe(t, p, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }, "GET")
	if rec.Code != 204 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestCacheEmptyOKBody(t *testing.T) {
	rec := cacheServe(t, CachePolicy{Public: true}, func(w http.ResponseWriter, r *http.Request) {}, "GET")
	if rec.Code != 200 || rec.Header().Get("ETag") == "" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}

var _ = net.IPv4
