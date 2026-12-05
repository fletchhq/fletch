package fletch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/httpengine"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/router"
)

type fastNoInput struct{ router.Public }

func (*fastNoInput) Bind(*router.Ctx) error { return nil }

type fastQueryInput struct {
	router.Public
	N string
}

func (in *fastQueryInput) Bind(c *router.Ctx) error {
	in.N, _ = c.Query("n")
	return nil
}

type fastFormInput struct {
	router.Public
	Name string `form:"name"`
}

func (in *fastFormInput) Bind(c *router.Ctx) error {
	if err := c.ParseFormLimit(8 << 20); err != nil {
		return err
	}
	return router.BindStruct(c, in)
}

type fastPage struct{ body string }

func (p fastPage) Render(_ context.Context, w io.Writer) error {
	_, err := io.WriteString(w, p.body)
	return err
}

// serveFastApp serves a with WithFastServer semantics on a loopback
// listener until the test ends, and returns its base URL.
func serveFastApp(t *testing.T, a *App, cfg serveConfig) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	ln, err := a.listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		served <- a.serveWith(ctx, ln, cfg)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop")
		}
	})
	base := "http://" + ln.Addr().String()
	waitHTTP(t, base+"/healthz")
	return base, cancel, served
}

// TestAppServeFastTakesTypedRoutesOnly drives App.ServeFast from a real
// httpengine.Server, recording which requests it served: typed routes
// under the default middleware only, with the response net/http would give.
func TestAppServeFastTakesTypedRoutesOnly(t *testing.T) {
	a := New(WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		router.GetText(r, "", "/text", func(c *router.Ctx, in *fastQueryInput) (string, error) { return "n=" + in.N, nil })
		router.GetJSON(r, "", "/json", func(*router.Ctx, *fastNoInput) (map[string]string, error) {
			return map[string]string{"message": "Hello, World!"}, nil
		})
		router.GetHTML(r, "", "/html", func(*router.Ctx, *fastNoInput) (router.Renderer, error) { return fastPage{"<b>hi</b>"}, nil })
		r.Handle(http.MethodGet, "/std", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "std") }))
		g := r.Group("/mw", func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Mw", "1")
				next.ServeHTTP(w, r)
			})
		})
		router.GetText(g, "", "/text", func(*router.Ctx, *fastNoInput) (string, error) { return "grouped", nil })
	}))
	var mu sync.Mutex
	fast := map[string]bool{}
	srv := httpengine.New(httpengine.WithHandler(a.Handler()), httpengine.WithFastHandler(httpengine.FastHandlerFunc(func(x *httpengine.Context) bool {
		ok := a.ServeFast(x)
		mu.Lock()
		fast[x.Path()] = ok
		mu.Unlock()
		return ok
	})))
	ln, err := httpengine.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	base := "http://" + ln.Addr().String()

	for i, tc := range []struct {
		path, body, ctype string
		fast              bool
	}{
		{"/text?n=3", "n=3", "text/plain; charset=utf-8", true},
		{"/json", `{"message":"Hello, World!"}`, "application/json", true},
		{"/html", "<b>hi</b>", "text/html; charset=utf-8", true},
		{"/std", "std", "text/plain; charset=utf-8", false},
		{"/mw/text", "grouped", "text/plain; charset=utf-8", false},
		{"/healthz", "", "application/json", false},
	} {
		req, _ := http.NewRequest("GET", base+tc.path, nil)
		req.Header.Set("X-Request-Id", "req-"+strconv.Itoa(i))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		path, _, _ := strings.Cut(tc.path, "?")
		mu.Lock()
		gotFast := fast[path]
		mu.Unlock()
		if gotFast != tc.fast {
			t.Errorf("%s: fast=%v, want %v", tc.path, gotFast, tc.fast)
		}
		if res.StatusCode != 200 || (tc.body != "" && string(b) != tc.body) || res.Header.Get("Content-Type") != tc.ctype {
			t.Errorf("%s: %d %q %q", tc.path, res.StatusCode, res.Header.Get("Content-Type"), b)
		}
		if path != "/healthz" && res.Header.Get("X-Request-Id") != req.Header.Get("X-Request-Id") {
			t.Errorf("%s: X-Request-Id %q, sent %q", tc.path, res.Header.Get("X-Request-Id"), req.Header.Get("X-Request-Id"))
		}
		if res.Header.Get("Date") == "" {
			t.Errorf("%s: no Date header", tc.path)
		}
	}
	res, err := http.Get(base + "/json")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if id := res.Header.Get("X-Request-Id"); len(id) != requestIDLen {
		t.Errorf("generated request ID %q", id)
	}
}

// TestFastServerLiveWebSocketSSEAndGracefulStop is TestGracefulStopSequence
// under WithFastServer: a Live WebSocket and an event stream through the
// adapter, a typed route next to them, then a stop that closes the socket
// with 1001 and ends the stream.
func TestFastServerLiveWebSocketSSEAndGracefulStop(t *testing.T) {
	streaming := make(chan struct{})
	streamEnded := make(chan struct{})
	a := New(WithFastServer(), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		MountLive(r, "counter", "/counter", func() live.Component { return &clickView{} })
		r.Handle(http.MethodGet, "/events", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			http.NewResponseController(w).Flush()
			close(streaming)
			<-r.Context().Done()
			close(streamEnded)
		}))
		router.GetText(r, "", "/typed", func(*router.Ctx, *fastNoInput) (string, error) { return "typed", nil })
	}))
	base, cancel, served := serveFastApp(t, a, serveConfig{grace: 5 * time.Second})
	ws := liveJoin(t, base, "/counter", nil)
	ctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"t":"ping"}`)); err != nil {
		t.Fatalf("writing to the Live socket: %v", err)
	}
	go func() {
		res, err := http.Get(base + "/events")
		if err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}()
	<-streaming
	res, err := http.Get(base + "/typed")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(b) != "typed" {
		t.Fatalf("typed route next to a socket and a stream: %q", b)
	}

	cancel()
	if _, code := closeOf(t, ws); code != websocket.StatusGoingAway {
		t.Fatalf("Live socket closed with %v, want 1001", code)
	}
	select {
	case <-streamEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("event stream not ended by the stop")
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
}

// TestFastServerTypedSSEEndsAtStop: a typed route that streams with
// router.SSE runs on the fast path, and a stop still ends its stream.
func TestFastServerTypedSSEEndsAtStop(t *testing.T) {
	ended := make(chan struct{})
	a := New(WithFastServer(), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		router.GetText(r, "", "/ticks", func(c *router.Ctx, _ *fastNoInput) (string, error) {
			err := router.SSE(c, func(ctx context.Context, s *router.SSEStream) error {
				if err := s.Send(router.Event{Event: "tick", Data: "1"}); err != nil {
					return err
				}
				<-ctx.Done()
				close(ended)
				return nil
			})
			return "", err
		})
	}))
	base, cancel, _ := serveFastApp(t, a, serveConfig{grace: 5 * time.Second})
	res, err := http.Get(base + "/ticks")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.Header.Get("Content-Type") != "text/event-stream" || res.Header.Get("X-Request-Id") == "" {
		t.Fatalf("typed SSE headers: %v", res.Header)
	}
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() && !strings.HasPrefix(sc.Text(), "data: 1") {
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("typed SSE stream not ended by the stop")
	}
}

// TestFastServerCSRFLiveSSE is TestRouterCSRFLetsLiveSSEThrough under
// WithFastServer: router-wide CSRF, a Live page over SSE+POST.
func TestFastServerCSRFLiveSSE(t *testing.T) {
	mw, err := CSRF([]byte("0123456789abcdef0123456789abcdef"), auth.WithCSRFSecure(false))
	if err != nil {
		t.Fatal(err)
	}
	a := New(WithFastServer(), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		r.Use(mw)
		MountLive(r, "counter", "/counter", func() live.Component { return &clickView{} }, live.WithTransport(live.TransportSSE))
	}))
	base, _, _ := serveFastApp(t, a, serveConfig{})
	res, err := http.Get(base + "/counter")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	sid := regexp.MustCompile(`data-f-sid="([^"]+)"`).FindSubmatch(page)
	fp := regexp.MustCompile(`data-f-fp="([^"]+)"`).FindSubmatch(page)
	tok := regexp.MustCompile(`data-f-csrf="([^"]+)"`).FindSubmatch(page)
	cks := res.Cookies()
	if res.StatusCode != 200 || sid == nil || fp == nil || tok == nil || len(cks) != 1 {
		t.Fatalf("GET /counter = %d, cookies %v", res.StatusCode, cks)
	}
	post := func(ctx context.Context, body map[string]any, token bool) *http.Response {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/counter", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if body["t"] == "join" {
			req.Header.Set("Accept", "text/event-stream")
		}
		if token {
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
	if res := post(context.Background(), join, false); res.StatusCode != http.StatusForbidden {
		t.Fatalf("join without the token = %d, want 403", res.StatusCode)
	} else {
		res.Body.Close()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := post(ctx, join, true)
	defer stream.Body.Close()
	if stream.StatusCode != 200 || stream.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("join with the token = %d %q", stream.StatusCode, stream.Header.Get("Content-Type"))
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
	ev := post(context.Background(), map[string]any{"t": "evt", "c": open.C, "ref": 1, "h": "h0"}, true)
	_, _ = io.Copy(io.Discard, ev.Body)
	ev.Body.Close()
	if ev.StatusCode != http.StatusAccepted {
		t.Fatalf("event POST = %d, want 202", ev.StatusCode)
	}
	if d := next(); d != `{"d":{"0":"1"},"ref":1,"seq":2,"t":"diff"}` {
		t.Fatalf("action diff = %s", d)
	}
}

// TestFastServerFormsMultipartAndSessions: typed POST routes on the fast
// path parse urlencoded and multipart bodies (a large upload included) and
// log a user in through the materialized net/http request and writer.
func TestFastServerFormsMultipartAndSessions(t *testing.T) {
	a := New(WithFastServer(), WithAllowMemoryQueue())
	cookie, err := a.SessionCookie([]byte("0123456789abcdef0123456789abcdef"), auth.WithSecure(false))
	if err != nil {
		t.Fatal(err)
	}
	a = New(WithFastServer(), WithAllowMemoryQueue(), WithSessions(a.Sessions()), WithRoutes(func(r *router.Router) {
		router.PostText(r, "", "/form", func(c *router.Ctx, in *fastFormInput) (string, error) {
			return "name=" + in.Name, nil
		})
		router.PostText(r, "", "/upload", func(c *router.Ctx, in *fastFormInput) (string, error) {
			fh := c.FormFile("file")
			if fh == nil {
				return "", &router.StatusError{Status: 400, Message: "no file"}
			}
			f, err := fh.Open()
			if err != nil {
				return "", err
			}
			defer f.Close()
			n, _ := io.Copy(io.Discard, f)
			return in.Name + ":" + fh.Filename + ":" + strconv.FormatInt(n, 10), nil
		})
		router.PostText(r, "", "/login", func(c *router.Ctx, in *fastFormInput) (string, error) {
			return "ok", cookie.Login(c.ResponseWriter(), c.Request(), in.Name, nil)
		})
		router.GetText(r, "", "/me", func(c *router.Ctx, _ *fastNoInput) (string, error) {
			user, err := cookie.Authenticate(c.Request())
			if err != nil || user == "" {
				return "", &router.StatusError{Status: 401, Message: "anonymous"}
			}
			return "user=" + user, nil
		})
	}))
	base, _, _ := serveFastApp(t, a, serveConfig{})

	res, err := http.PostForm(base+"/form", map[string][]string{"name": {"Ada Lovelace"}})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(res.Body); string(b) != "name=Ada Lovelace" {
		t.Fatalf("urlencoded form: %d %q", res.StatusCode, b)
	}
	res.Body.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("name", "report"); err != nil {
		t.Fatalf("mw.WriteField: %v", err)
	}
	fw, _ := mw.CreateFormFile("file", "data.bin")
	_, _ = fw.Write(bytes.Repeat([]byte{7}, 300<<10))
	mw.Close()
	res, err = http.Post(base+"/upload", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(res.Body); string(b) != "report:data.bin:307200" {
		t.Fatalf("multipart upload: %d %q", res.StatusCode, b)
	}
	res.Body.Close()

	res, err = http.PostForm(base+"/login", map[string][]string{"name": {"u1"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	cks := res.Cookies()
	if res.StatusCode != 200 || len(cks) == 0 {
		t.Fatalf("login: %d cookies %v", res.StatusCode, cks)
	}
	req, _ := http.NewRequest("GET", base+"/me", nil)
	req.AddCookie(cks[0])
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(res.Body); string(b) != "user=u1" {
		t.Fatalf("session: %d %q", res.StatusCode, b)
	}
	res.Body.Close()
	res, err = http.Get(base + "/me")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatalf("no cookie: %d", res.StatusCode)
	}
}

// TestFastServerPanicIs500: a panicking typed route on the fast path is a
// 500 carrying the request ID, and the connection keeps serving.
func TestFastServerPanicIs500(t *testing.T) {
	a := New(WithFastServer(), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		router.GetText(r, "", "/boom", func(*router.Ctx, *fastNoInput) (string, error) { panic("kaboom") })
		router.GetText(r, "", "/ok", func(*router.Ctx, *fastNoInput) (string, error) { return "ok", nil })
	}))
	base, _, _ := serveFastApp(t, a, serveConfig{})
	tr := &http.Transport{MaxConnsPerHost: 1}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr}
	res, err := c.Get(base + "/boom")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 500 || res.Header.Get("X-Request-Id") == "" || !strings.Contains(string(b), "Internal Server Error") {
		t.Fatalf("panic: %d %v %q", res.StatusCode, res.Header, b)
	}
	if res, err = c.Get(base + "/ok"); err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if string(b) != "ok" {
		t.Fatalf("after the panic: %q", b)
	}
}

// TestFastServerDefaultIsNetHTTP: without WithFastServer an app still
// serves with net/http's server.
func TestFastServerDefaultIsNetHTTP(t *testing.T) {
	if _, ok := New().newServer(http.NotFoundHandler(), false).(*http.Server); !ok {
		t.Fatal("default server is not *http.Server")
	}
	if _, ok := New(WithFastServer()).newServer(http.NotFoundHandler(), false).(*httpengine.Server); !ok {
		t.Fatal("WithFastServer server is not *httpengine.Server")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if err := New(WithFastServer()).ListenAndServe(canceledCtx(), ln.Addr().String()); err != nil && !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("ListenAndServe with a done context: %v", err)
	}
}

func canceledCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// TestFastServerInlineRoutes: a route registered through Inline is served
// on the event loop, a blocking route next to it is not, and an inline
// route that panics or reads its request context still behaves.
func TestFastServerInlineRoutes(t *testing.T) {
	block := make(chan struct{})
	blocked := make(chan struct{})
	a := New(WithFastServer(httpengine.WithWorkers(1)), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		fast := r.Inline()
		router.GetText(fast, "", "/inline", func(c *router.Ctx, in *fastQueryInput) (string, error) {
			return "n=" + in.N + " id=" + RequestIDFrom(c.Context()), nil
		})
		router.GetText(fast, "", "/inline/boom", func(*router.Ctx, *fastNoInput) (string, error) { panic("kaboom") })
		router.GetText(r, "", "/block", func(*router.Ctx, *fastNoInput) (string, error) {
			close(blocked)
			<-block
			return "unblocked", nil
		})
	}))
	if !a.hasInlineRoutes() {
		t.Fatal("hasInlineRoutes false for an app with inline routes")
	}
	base, _, _ := serveFastApp(t, a, serveConfig{})
	slow := make(chan string, 1)
	go func() {
		res, err := http.Get(base + "/block")
		if err != nil {
			slow <- err.Error()
			return
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		slow <- string(b)
	}()
	<-blocked
	c := &http.Client{Timeout: 2 * time.Second}
	req, _ := http.NewRequest("GET", base+"/inline?n=4", nil)
	req.Header.Set("X-Request-Id", "inline-1")
	res, err := c.Do(req)
	if err != nil {
		t.Fatalf("inline route while a blocking one runs: %v", err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(b) != "n=4 id=inline-1" || res.Header.Get("X-Request-Id") != "inline-1" {
		t.Fatalf("inline: %q %v", b, res.Header)
	}
	if res, err = c.Get(base + "/inline/boom"); err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 500 || len(res.Header.Get("X-Request-Id")) != requestIDLen || !strings.Contains(string(b), "Internal Server Error") {
		t.Fatalf("inline panic: %d %v %q", res.StatusCode, res.Header, b)
	}
	close(block)
	if got := <-slow; got != "unblocked" {
		t.Fatalf("blocking route: %q", got)
	}
}

// TestFastScopeLazyRequestID: on the fast path the request context is
// built only when a route reads it, and then carries the same request ID
// the response header has, generated or sent by the client.
func TestFastScopeLazyRequestID(t *testing.T) {
	a := New(WithFastServer(), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		router.GetText(r, "", "/id", func(c *router.Ctx, _ *fastNoInput) (string, error) {
			return RequestIDFrom(c.Context()), nil
		})
		router.GetText(r, "", "/plain", func(*router.Ctx, *fastNoInput) (string, error) { return "plain", nil })
	}))
	base, _, _ := serveFastApp(t, a, serveConfig{})
	for _, sent := range []string{"", "client-id-1", "bad id!"} {
		req, _ := http.NewRequest("GET", base+"/id", nil)
		if sent != "" {
			req.Header.Set("X-Request-Id", sent)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		got := res.Header.Get("X-Request-Id")
		if string(b) != got || got == "" || sent == "client-id-1" && got != sent || sent != "client-id-1" && len(got) != requestIDLen {
			t.Errorf("sent %q: header %q, context %q", sent, got, b)
		}
	}
	res, err := http.Get(base + "/plain")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if len(res.Header.Get("X-Request-Id")) != requestIDLen {
		t.Errorf("plain route request ID %q", res.Header.Get("X-Request-Id"))
	}
}
