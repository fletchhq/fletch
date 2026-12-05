package httpengine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testServer struct {
	srv  *Server
	addr string
	done chan error
}

func startServer(t *testing.T, opts ...Option) *testServer {
	t.Helper()
	ln, err := Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return serveOn(t, ln, opts...)
}

func serveOn(t *testing.T, ln net.Listener, opts ...Option) *testServer {
	t.Helper()
	ts := &testServer{srv: New(opts...), addr: ln.Addr().String(), done: make(chan error, 1)}
	go func() { ts.done <- ts.srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ts.srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if err := <-ts.done; !errors.Is(err, ErrServerClosed) {
			t.Errorf("Serve returned %v", err)
		}
	})
	return ts
}

func (ts *testServer) dial(t *testing.T) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", ts.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	return c, bufio.NewReader(c)
}

type driver struct {
	name string
	opts []Option
}

var drivers = []driver{
	{"goroutine", []Option{WithReactor(false)}},
	{"reactor", nil},
	{"inline", []Option{WithInlineDispatch(true)}},
	{"mixed", []Option{withMixedInline()}},
}

// testFast serves the /fast routes itself and passes everything else on.
func testFast(x *Context) bool {
	switch x.Path() {
	case "/fast":
		x.SetContentType("text/plain")
		x.SetHeader("X-Query", string(x.QueryBytes("q")))
		x.WriteString("fast " + x.Method() + " " + x.Path() + " " + x.RawQuery())
	case "/fast/json":
		_ = x.WriteJSON(map[string]string{"message": "Hello, World!"})
	case "/fast/body":
		b, err := x.Body()
		if err != nil {
			x.SetStatus(http.StatusRequestEntityTooLarge)
			return true
		}
		_, _ = x.Write(b)
	case "/fast/status":
		x.SetStatus(http.StatusNoContent)
	case "/fast/stream":
		w := x.ResponseWriter()
		w.Header().Set("Content-Type", "text/plain")
		for i := range 3 {
			fmt.Fprintf(w, "part%d;", i)
			w.(http.Flusher).Flush()
		}
	case "/fast/panic":
		panic("fast boom")
	default:
		return false
	}
	return true
}

func testMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Method", r.Method)
		w.Header().Set("X-Proto", r.Proto)
		w.Header().Set("X-Content-Length", strconv.FormatInt(r.ContentLength, 10))
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello "+r.URL.Query().Get("n"))
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		for i := range 3 {
			fmt.Fprintf(w, "chunk%d\n", i)
			w.(http.Flusher).Flush()
		}
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		_, _ = w.Write([]byte(strings.Repeat("x", n)))
	})
	mux.HandleFunc("/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	mux.HandleFunc("/hijack", func(w http.ResponseWriter, r *http.Request) {
		nc, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer nc.Close()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: echo\r\nConnection: Upgrade\r\n\r\n")
		brw.Flush()
		line, _ := brw.ReadString('\n')
		_, _ = brw.WriteString("echo:" + line)
		brw.Flush()
	})
	return mux
}

func allHandlers(opts ...Option) []Option {
	return append([]Option{WithHandler(testMux()), WithFastHandler(FastHandlerFunc(testFast)), WithServerName("test")}, opts...)
}

func forDrivers(t *testing.T, fn func(t *testing.T, d driver)) {
	t.Helper()

	for _, d := range drivers {
		t.Run(d.name, func(t *testing.T) { fn(t, d) })
	}
}

func readResp(t *testing.T, br *bufio.Reader, method string) (*http.Response, string) {
	t.Helper()
	resp, err := http.ReadResponse(br, &http.Request{Method: method})
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	return resp, string(b)
}

func TestPipelining(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		for _, depth := range []int{16, 64} {
			c, br := ts.dial(t)
			var sb strings.Builder
			for i := range depth {
				if i%2 == 0 {
					fmt.Fprintf(&sb, "GET /fast?q=%d HTTP/1.1\r\nHost: x\r\n\r\n", i)
				} else {
					fmt.Fprintf(&sb, "GET /hello?n=%d HTTP/1.1\r\nHost: x\r\n\r\n", i)
				}
			}
			if _, err := io.WriteString(c, sb.String()); err != nil {
				t.Fatal(err)
			}
			for i := range depth {
				resp, body := readResp(t, br, "GET")
				want := fmt.Sprintf("hello %d", i)
				if i%2 == 0 {
					want = fmt.Sprintf("fast GET /fast q=%d", i)
				}
				if resp.StatusCode != 200 || body != want {
					t.Fatalf("depth %d response %d: %d %q, want %q", depth, i, resp.StatusCode, body, want)
				}
			}
		}
	})
}

type countingListener struct {
	net.Listener
	writes atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &countingConn{Conn: c, l: l}, nil
}

type countingConn struct {
	net.Conn
	l *countingListener
}

func (c *countingConn) Write(b []byte) (int, error) {
	c.l.writes.Add(1)
	return c.Conn.Write(b)
}

// TestPipelineOneWrite: a pipelined batch that arrives in one read is
// answered with one write.
func TestPipelineOneWrite(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cl := &countingListener{Listener: ln}
	ts := serveOn(t, cl, allHandlers()...)
	c, br := ts.dial(t)
	req := strings.Repeat("GET /fast HTTP/1.1\r\nHost: x\r\n\r\n", 16)
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	for range 16 {
		readResp(t, br, "GET")
	}
	if n := cl.writes.Load(); n != 1 {
		t.Fatalf("16 pipelined responses took %d writes, want 1", n)
	}
}

func TestKeepAliveAndClose(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		c, br := ts.dial(t)
		for _, path := range []string{"/fast", "/hello"} {
			_, _ = io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
			resp, _ := readResp(t, br, "GET")
			if resp.Close {
				t.Fatalf("%s: keep-alive response marked close", path)
			}
		}
		_, _ = io.WriteString(c, "GET /fast HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
		resp, _ := readResp(t, br, "GET")
		if !resp.Close {
			t.Fatalf("Connection: close not echoed: %v", resp.Header)
		}
		if _, err := br.ReadByte(); err != io.EOF {
			t.Fatalf("connection still open after Connection: close: %v", err)
		}
	})
}

func TestHTTP10(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "GET /fast HTTP/1.0\r\nConnection: keep-alive\r\n\r\n")
		resp, body := readResp(t, br, "GET")
		if resp.Proto != "HTTP/1.0" || resp.Header.Get("Connection") != "keep-alive" || body != "fast GET /fast " {
			t.Fatalf("1.0 keep-alive: %s %v %q", resp.Proto, resp.Header, body)
		}
		_, _ = io.WriteString(c, "GET /stream HTTP/1.0\r\n\r\n")
		resp, body = readResp(t, br, "GET")
		if len(resp.TransferEncoding) != 0 || body != "chunk0\nchunk1\nchunk2\n" {
			t.Fatalf("1.0 streaming: %v %q", resp.TransferEncoding, body)
		}
		if _, err := br.ReadByte(); err != io.EOF {
			t.Fatalf("1.0 connection without keep-alive stayed open: %v", err)
		}
	})
}

func TestHEAD(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "HEAD /hello?n=1 HTTP/1.1\r\nHost: x\r\n\r\nHEAD /fast HTTP/1.1\r\nHost: x\r\n\r\nGET /hello?n=2 HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, body := readResp(t, br, "HEAD")
		if body != "" || resp.ContentLength != int64(len("hello 1")) {
			t.Fatalf("HEAD adapter: %d %q", resp.ContentLength, body)
		}
		resp, body = readResp(t, br, "HEAD")
		if body != "" || resp.ContentLength != int64(len("fast HEAD /fast ")) {
			t.Fatalf("HEAD fast: %d %q", resp.ContentLength, body)
		}
		if _, body = readResp(t, br, "GET"); body != "hello 2" {
			t.Fatalf("request after HEAD: %q", body)
		}
	})
}

func TestChunked(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n5;ext=1\r\nhello\r\n6\r\n world\r\n0\r\nX-Trailer: t\r\n\r\n"+
			"POST /fast/body HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n"+
			"GET /stream HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, body := readResp(t, br, "POST")
		if body != "hello world" || resp.Header.Get("X-Content-Length") != "-1" {
			t.Fatalf("chunked request: %q %v", body, resp.Header)
		}
		if _, body = readResp(t, br, "POST"); body != "abc" {
			t.Fatalf("chunked fast body: %q", body)
		}
		resp, body = readResp(t, br, "GET")
		if len(resp.TransferEncoding) != 1 || resp.TransferEncoding[0] != "chunked" || body != "chunk0\nchunk1\nchunk2\n" {
			t.Fatalf("chunked response: %v %q", resp.TransferEncoding, body)
		}
	})
}

func TestLargeBodies(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		c, br := ts.dial(t)
		big := strings.Repeat("abcdefgh", 300<<10/8)
		go fmt.Fprintf(c, "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%sGET /big?n=%d HTTP/1.1\r\nHost: x\r\n\r\n", len(big), big, len(big))
		if _, body := readResp(t, br, "POST"); body != big {
			t.Fatalf("echo of %d bytes returned %d", len(big), len(body))
		}
		if _, body := readResp(t, br, "GET"); len(body) != len(big) {
			t.Fatalf("big response: %d bytes", len(body))
		}
	})
}

func TestExpectContinue(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nExpect: 100-continue\r\n\r\n")
		line, err := br.ReadString('\n')
		if err != nil || line != "HTTP/1.1 100 Continue\r\n" {
			t.Fatalf("interim response: %q %v", line, err)
		}
		if blank, _ := br.ReadString('\n'); blank != "\r\n" {
			t.Fatalf("interim response not terminated: %q", blank)
		}
		_, _ = io.WriteString(c, "hello")
		if _, body := readResp(t, br, "POST"); body != "hello" {
			t.Fatalf("body after 100-continue: %q", body)
		}

		_, _ = io.WriteString(c, "POST /hello HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\nExpect: 100-continue\r\n\r\n")
		resp, _ := readResp(t, br, "POST")
		if !resp.Close {
			t.Fatal("handler ignored the body without 100 Continue; connection must close")
		}
	})
}

func TestRejectsMalformedRequests(t *testing.T) {
	cases := []struct {
		name, req string
		status    int
	}{
		{"CL and TE", "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n", 400},
		{"TE and CL", "POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nContent-Length: 3\r\n\r\n0\r\n\r\n", 400},
		{"differing CL", "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\nContent-Length: 4\r\n\r\nabcd", 400},
		{"CL list", "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 3, 4\r\n\r\nabcd", 400},
		{"signed CL", "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: +3\r\n\r\nabc", 400},
		{"obs-fold", "GET /hello HTTP/1.1\r\nHost: x\r\nX-A: a\r\n b\r\n\r\n", 400},
		{"bare LF", "GET /hello HTTP/1.1\nHost: x\n\n", 400},
		{"bare LF in header", "GET /hello HTTP/1.1\r\nHost: x\nX: y\r\n\r\n", 400},
		{"bare CR in value", "GET /hello HTTP/1.1\r\nHost: x\r\nX-A: a\rb\r\n\r\n", 400},
		{"NUL in value", "GET /hello HTTP/1.1\r\nHost: x\r\nX-A: a\x00b\r\n\r\n", 400},
		{"space before colon", "GET /hello HTTP/1.1\r\nHost: x\r\nX-A : b\r\n\r\n", 400},
		{"bad name", "GET /hello HTTP/1.1\r\nHost: x\r\nX(A): b\r\n\r\n", 400},
		{"CTL in target", "GET /he\x01llo HTTP/1.1\r\nHost: x\r\n\r\n", 400},
		{"no host", "GET /hello HTTP/1.1\r\n\r\n", 400},
		{"two hosts", "GET /hello HTTP/1.1\r\nHost: a\r\nHost: b\r\n\r\n", 400},
		{"gzip TE", "POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: gzip, chunked\r\n\r\n0\r\n\r\n", 501},
		{"TE in 1.0", "POST /echo HTTP/1.0\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n", 400},
		{"bad version", "GET /hello HTTP/2.0\r\nHost: x\r\n\r\n", 505},
		{"bad expect", "GET /hello HTTP/1.1\r\nHost: x\r\nExpect: something\r\n\r\n", 417},
		{"huge header", "GET /hello HTTP/1.1\r\nHost: x\r\nX-Big: " + strings.Repeat("a", 3000) + "\r\n\r\n", 431},
		{"huge body", "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 100000\r\n\r\n", 413},
	}
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(append(d.opts, WithMaxHeaderBytes(2048), WithMaxBodyBytes(1024))...)...)
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c, br := ts.dial(t)
				_, _ = io.WriteString(c, tc.req+"GET /hello?n=smuggled HTTP/1.1\r\nHost: x\r\n\r\n")
				resp, _ := readResp(t, br, "GET")
				if resp.StatusCode != tc.status {
					t.Fatalf("status %d, want %d", resp.StatusCode, tc.status)
				}
				if !resp.Close {
					t.Fatal("rejected request did not close the connection")
				}
				if b, err := io.ReadAll(br); len(b) != 0 {
					t.Fatalf("bytes after the rejection (a second request was served): %q %v", b, err)
				}
			})
		}
	})
}

func TestMalformedChunks(t *testing.T) {
	for _, body := range []string{
		"zz\r\nabc\r\n0\r\n\r\n",
		"3\r\nabcX\r\n0\r\n\r\n",
		"3\nabc\r\n0\r\n\r\n",
		"-3\r\nabc\r\n0\r\n\r\n",
		"3\r\nabc\r\n0\r\nbad trailer\r\n\r\n",
	} {
		forDrivers(t, func(t *testing.T, d driver) {
			t.Helper()

			ts := startServer(t, allHandlers(d.opts...)...)
			c, br := ts.dial(t)
			_, _ = io.WriteString(c, "POST /echo HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n"+body+"GET /hello?n=smuggled HTTP/1.1\r\nHost: x\r\n\r\n")
			resp, _ := readResp(t, br, "POST")
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("%q: status %d, want 400 from the handler's body error", body, resp.StatusCode)
			}
			if b, _ := io.ReadAll(br); strings.Contains(string(b), "smuggled") {
				t.Fatalf("%q: request after a broken body was served", body)
			}
		})
	}
}

func TestResponseHeaderInjection(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Evil", "a\r\nSet-Cookie: pwned=1")
		w.Header()["Bad Key"] = []string{"v"}
	})
	ts := startServer(t, WithHandler(mux))
	c, br := ts.dial(t)
	_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	resp, _ := readResp(t, br, "GET")
	if resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("X-Evil") != "a  Set-Cookie: pwned=1" {
		t.Fatalf("header injection: %v", resp.Header)
	}
}

func TestDateAndServerHeaders(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "GET /fast/json HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, body := readResp(t, br, "GET")
		date, err := http.ParseTime(resp.Header.Get("Date"))
		if err != nil || time.Since(date).Abs() > 3*time.Second {
			t.Fatalf("Date %q: %v", resp.Header.Get("Date"), err)
		}
		if resp.Header.Get("Server") != "test" || resp.Header.Get("Content-Type") != "application/json" || body != `{"message":"Hello, World!"}` {
			t.Fatalf("json response: %v %q", resp.Header, body)
		}
	})
}

func TestFastFallsThroughAndStreams(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "GET /fast/stream HTTP/1.1\r\nHost: x\r\n\r\nGET /fast/status HTTP/1.1\r\nHost: x\r\n\r\nGET /fast HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, body := readResp(t, br, "GET")
		if body != "part0;part1;part2;" || resp.TransferEncoding[0] != "chunked" {
			t.Fatalf("stream through ResponseWriter: %q", body)
		}
		if resp, _ = readResp(t, br, "GET"); resp.StatusCode != 204 || resp.ContentLength > 0 {
			t.Fatalf("204: %d %d", resp.StatusCode, resp.ContentLength)
		}
		if _, body = readResp(t, br, "GET"); body != "fast GET /fast " {
			t.Fatalf("after the stream: %q", body)
		}
	})
}

func TestHijack(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "GET /hijack HTTP/1.1\r\nHost: x\r\n\r\nping\n")
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != 101 {
			t.Fatalf("hijack: %v %v", resp, err)
		}
		line, err := br.ReadString('\n')
		if err != nil || line != "echo:ping\n" {
			t.Fatalf("hijacked echo: %q %v", line, err)
		}
	})
}

func TestPanicClosesConnection(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(d.opts...)...)
		for _, path := range []string{"/panic", "/fast/panic"} {
			c, br := ts.dial(t)
			_, _ = io.WriteString(c, "GET /hello?n=1 HTTP/1.1\r\nHost: x\r\n\r\nGET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
			if _, body := readResp(t, br, "GET"); body != "hello 1" {
				t.Fatalf("response before the panic: %q", body)
			}
			if _, err := http.ReadResponse(br, nil); err == nil {
				t.Fatalf("%s: got a response from a panicking handler", path)
			}
		}
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "GET /fast HTTP/1.1\r\nHost: x\r\n\r\n")
		if _, body := readResp(t, br, "GET"); body != "fast GET /fast " {
			t.Fatalf("server after a panic: %q", body)
		}
	})
}

func TestTimeouts(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(append(d.opts, WithReadTimeout(300*time.Millisecond), WithIdleTimeout(300*time.Millisecond))...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "GET /fast HTTP/1.1\r\nHo")
		start := time.Now()
		if _, err := br.ReadByte(); err == nil {
			t.Fatal("partial request got a response")
		}
		if el := time.Since(start); el > 3*time.Second {
			t.Fatalf("read timeout took %v", el)
		}
		c, br = ts.dial(t)
		_, _ = io.WriteString(c, "GET /fast HTTP/1.1\r\nHost: x\r\n\r\n")
		readResp(t, br, "GET")
		start = time.Now()
		if _, err := br.ReadByte(); err == nil {
			t.Fatal("idle connection got data")
		}
		if el := time.Since(start); el > 3*time.Second {
			t.Fatalf("idle timeout took %v", el)
		}
	})
}

func TestRequestContextCanceledOnDisconnect(t *testing.T) {
	canceled := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/wait", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(5 * time.Second):
		}
	})
	ts := startServer(t, WithHandler(mux))
	c, _ := ts.dial(t)
	_, _ = io.WriteString(c, "GET /wait HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(100 * time.Millisecond)
	c.Close()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("request context not canceled when the client went away")
	}
}

func TestGracefulShutdown(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		started := make(chan struct{})
		release := make(chan struct{})
		fast := FastHandlerFunc(func(x *Context) bool {
			if x.Path() != "/slow" {
				return false
			}
			close(started)
			<-release
			x.WriteString("done")
			return true
		})
		ln, err := Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		opts := append([]Option{WithFastHandler(fast)}, d.opts...)
		if d.name == "inline" {
			opts = append(opts, WithInlineDispatch(false), WithReactor(false))
		}
		srv := New(opts...)
		served := make(chan error, 1)
		go func() { served <- srv.Serve(ln) }()
		idle, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer idle.Close()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n")
		<-started
		shut := make(chan error, 1)
		go func() { shut <- srv.Shutdown(context.Background()) }()
		time.Sleep(100 * time.Millisecond)
		select {
		case err := <-shut:
			t.Fatalf("Shutdown returned with a request in flight: %v", err)
		default:
		}
		close(release)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		resp, body := readResp(t, bufio.NewReader(c), "GET")
		if body != "done" || !resp.Close {
			t.Fatalf("in-flight response: %q close=%v", body, resp.Close)
		}
		if err := <-shut; err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if err := <-served; !errors.Is(err, ErrServerClosed) {
			t.Fatalf("Serve: %v", err)
		}
		_ = idle.SetDeadline(time.Now().Add(time.Second))
		if _, err := idle.Read(make([]byte, 1)); err == nil {
			t.Fatal("idle connection survived Shutdown")
		}
		if _, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
			t.Log("listener still accepting after Shutdown (kernel backlog)")
		}
	})
}

// TestConcurrentConnections: a blocking fast handler on one connection does
// not hold up the others (no head-of-line blocking across connections).
func TestConcurrentConnections(t *testing.T) {
	for _, d := range drivers[:2] {
		t.Run(d.name, func(t *testing.T) {
			block := make(chan struct{})
			fast := FastHandlerFunc(func(x *Context) bool {
				if x.Path() == "/block" {
					<-block
				}
				x.WriteString("ok")
				return true
			})
			ts := startServer(t, append([]Option{WithFastHandler(fast), WithWorkers(1)}, d.opts...)...)
			c1, _ := ts.dial(t)
			_, _ = io.WriteString(c1, "GET /block HTTP/1.1\r\nHost: x\r\n\r\n")
			time.Sleep(50 * time.Millisecond)
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					c, br := ts.dial(t)
					_, _ = io.WriteString(c, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n")
					readResp(t, br, "GET")
				}()
			}
			wg.Wait()
			close(block)
		})
	}
}

func TestHeaderTimeoutResistsTrickle(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, allHandlers(append(d.opts, WithReadHeaderTimeout(400*time.Millisecond))...)...)
		c, _ := ts.dial(t)
		start := time.Now()
		head := "GET /fast HTTP/1.1\r\nHost: x\r\nX-Slow: " + strings.Repeat("a", 100)
		for i := 0; i < len(head); i++ {
			if _, err := c.Write([]byte{head[i]}); err != nil {
				break
			}
			if time.Since(start) > 5*time.Second {
				t.Fatal("server kept a trickling head open past 5s")
			}
			time.Sleep(50 * time.Millisecond)
		}
		if el := time.Since(start); el < 300*time.Millisecond {
			t.Fatalf("closed after %v, before the header timeout", el)
		}
	})
}

func TestHeaderTimeoutSparesSlowBody(t *testing.T) {
	ts := startServer(t, allHandlers(WithReactor(false), WithReadHeaderTimeout(200*time.Millisecond))...)
	c, br := ts.dial(t)
	_, _ = io.WriteString(c, "POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\nab")
	time.Sleep(500 * time.Millisecond)
	_, _ = io.WriteString(c, "cd")
	if _, body := readResp(t, br, "POST"); body != "abcd" {
		t.Fatalf("slow body: %q", body)
	}
}

// TestHijackFlushesPendingHeader: WriteHeader(101) then Hijack sends the
// 101 with the handler's headers first, as net/http does; WebSocket
// libraries rely on it.
func TestHijackFlushesPendingHeader(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Upgrade", "websocket")
		w.Header().Set("Connection", "Upgrade")
		w.WriteHeader(http.StatusSwitchingProtocols)
		nc, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer nc.Close()
		line, _ := brw.ReadString('\n')
		_, _ = brw.WriteString("echo:" + line)
		brw.Flush()
	})
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, append([]Option{WithHandler(mux), WithFastHandler(FastHandlerFunc(testFast))}, d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != 101 || resp.Header.Get("Connection") != "Upgrade" || resp.Header.Get("Upgrade") != "websocket" {
			t.Fatalf("101: %v %v", resp, err)
		}
		_, _ = io.WriteString(c, "ping\n")
		if line, _ := br.ReadString('\n'); line != "echo:ping\n" {
			t.Fatalf("after 101: %q", line)
		}
	})
}
