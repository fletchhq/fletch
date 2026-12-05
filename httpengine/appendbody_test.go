package httpengine

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// appendBody appends a body with fn through StartBody, as router does.
func appendBody(x *Context, status int, ctype string, fn func([]byte) ([]byte, error)) error {
	b, err := fn(x.StartBody(status, ctype))
	if err != nil {
		x.AbortBody()
		return err
	}
	x.EndBody(b)
	return nil
}

func appendBodyHandler(x *Context) bool {
	n, _ := strconv.Atoi(string(x.QueryBytes("n")))
	body := func(dst []byte) ([]byte, error) { return append(dst, strings.Repeat("b", n)...), nil }
	switch x.Path() {
	case "/sized":
		_ = appendBody(x, http.StatusCreated, "text/plain", body)
	case "/after":
		_ = appendBody(x, http.StatusOK, "text/plain", body)
		x.SetHeader("X-After", "1")
		x.SetStatus(http.StatusAccepted)
		x.WriteString("+tail")
		if got := string(x.ResponseBody()); got != strings.Repeat("b", n)+"+tail" {
			x.WriteString(" bad ResponseBody " + got)
		}
	case "/reset":
		_ = appendBody(x, http.StatusOK, "text/plain", body)
		x.ResetResponse()
		x.WriteString("reset")
	case "/replace":
		_ = appendBody(x, http.StatusOK, "text/plain", body)
		x.SetResponseBody([]byte("replaced"))
	case "/writer":
		_ = appendBody(x, http.StatusOK, "text/plain", body)
		w := x.ResponseWriter()
		w.Header().Set("X-Writer", "1")
		_, _ = io.WriteString(w, "+w")
	case "/fails":
		err := appendBody(x, http.StatusTeapot, "text/x-fail", func(dst []byte) ([]byte, error) {
			return append(dst, "partial"...), errors.New("no")
		})
		x.WriteString("after " + err.Error())
	case "/twice":
		_ = appendBody(x, http.StatusOK, "text/plain", body)
		_ = appendBody(x, http.StatusOK, "text/plain", body)
	case "/unended":
		dst := x.StartBody(http.StatusOK, "text/plain")
		_ = append(dst, "never ended"...)
	case "/panic":
		_ = appendBody(x, http.StatusOK, "text/plain", body)
		panic("after AppendBody")
	default:
		return false
	}
	return true
}

func pipeline(t *testing.T, ts *testServer, method string, targets ...string) []string {
	t.Helper()
	c, br := ts.dial(t)
	var sb strings.Builder
	for _, target := range targets {
		fmt.Fprintf(&sb, "%s %s HTTP/1.1\r\nHost: x\r\n\r\n", method, target)
	}
	if _, err := io.WriteString(c, sb.String()); err != nil {
		t.Fatal(err)
	}
	var got []string
	for range targets {
		resp, body := readResp(t, br, method)
		got = append(got, fmt.Sprintf("%d %s %s %s %v|%s", resp.StatusCode, resp.Header.Get("Content-Type"),
			resp.Header.Get("Content-Length"), resp.Header.Get("X-After")+resp.Header.Get("X-Writer"), resp.Header.Get("Date") != "", body))
	}
	return got
}

// TestAppendBody: a body appended straight to the connection's output has
// the right Content-Length whatever its digit count, in a pipelined batch,
// and later changes to the response still apply.
func TestAppendBody(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, append([]Option{WithFastHandler(FastHandlerFunc(appendBodyHandler))}, d.opts...)...)
		got := pipeline(t, ts, "GET", "/sized?n=5", "/sized?n=50", "/sized?n=5000", "/sized?n=0", "/sized?n=123456", "/sized?n=7")
		for i, n := range []int{5, 50, 5000, 0, 123456, 7} {
			want := fmt.Sprintf("201 text/plain %d  true|%s", n, strings.Repeat("b", n))
			if got[i] != want {
				t.Fatalf("response %d: %.80q, want %.80q", i, got[i], want)
			}
		}
		got = pipeline(t, ts, "GET", "/after?n=3", "/reset?n=3", "/replace?n=3", "/writer?n=3", "/fails", "/twice?n=2", "/unended")
		for i, want := range []string{
			"202 text/plain 8 1 true|bbb+tail",
			"200  5  true|reset",
			"200 text/plain 8  true|replaced",
			"200 text/plain 5 1 true|bbb+w",
			"200  8  true|after no",
			"200 text/plain 4  true|bbbb",
			"200  0  true|",
		} {
			if got[i] != want {
				t.Errorf("response %d: %q, want %q", i, got[i], want)
			}
		}
		if got := pipeline(t, ts, "HEAD", "/sized?n=42"); got[0] != "201 text/plain 42  true|" {
			t.Errorf("HEAD: %q", got[0])
		}
	})
}

// TestAppendBodyPanicSendsNothing: a handler that panics after AppendBody
// gets no response; the connection closes after the earlier ones.
func TestAppendBodyPanicSendsNothing(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, append([]Option{WithFastHandler(FastHandlerFunc(appendBodyHandler))}, d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "GET /sized?n=2 HTTP/1.1\r\nHost: x\r\n\r\nGET /panic?n=2 HTTP/1.1\r\nHost: x\r\n\r\n")
		if _, body := readResp(t, br, "GET"); body != "bb" {
			t.Fatalf("first response %q", body)
		}
		if rest, _ := io.ReadAll(br); len(rest) != 0 {
			t.Fatalf("a panicking handler's response went out: %q", rest)
		}
	})
}

func TestStartBodyDoesNotAllocate(t *testing.T) {
	startDateClock()
	defer stopDateClock()
	c := newConn(New(), nil)
	c.body.done = true
	x := &c.ctx
	req := &request{minor: 1, method: []byte("GET")}
	c.req = *req
	body := []byte("Hello, World!")
	fn := func(dst []byte) ([]byte, error) { return append(dst, body...), nil }
	x.reset(c, &c.req)
	_ = appendBody(x, http.StatusOK, "text/plain", fn)
	if allocs := testing.AllocsPerRun(100, func() {
		c.out = c.out[:0]
		x.reset(c, &c.req)
		_ = appendBody(x, http.StatusOK, "text/plain", fn)
		c.finishFast(x)
	}); allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
	if !strings.HasSuffix(string(c.out), "Content-Length: 13\r\n\r\nHello, World!") {
		t.Fatalf("out %q", c.out)
	}
}
