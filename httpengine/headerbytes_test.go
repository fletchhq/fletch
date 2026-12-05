package httpengine

import (
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestSetHeaderBytesReusesStorage(t *testing.T) {
	x := &Context{}
	x.reset(nil, &request{})
	id := []byte("abc")
	x.SetHeaderBytes("X-Id", id)
	id[0] = 'z'
	if got := string(x.ResponseHeader("x-id")); got != "abc" {
		t.Fatalf("ResponseHeader after the caller reused its buffer: %q", got)
	}
	x.SetHeader("Content-Type", "text/plain")
	x.SetContentType("application/json")
	if got := string(x.ResponseHeader("content-type")); got != "application/json" {
		t.Fatalf("ResponseHeader(Content-Type) = %q", got)
	}
	if x.ResponseHeader("X-Missing") != nil {
		t.Fatal("ResponseHeader of an unset key is not nil")
	}
	w := x.ResponseWriter()
	x.hbuf[0] = 'q'
	if got := w.Header().Get("X-Id"); got != "abc" {
		t.Fatalf("map header after the Context reused its storage: %q", got)
	}
	req := &request{}
	x.reset(nil, req)
	if allocs := testing.AllocsPerRun(100, func() {
		x.reset(nil, req)
		x.SetHeaderBytes("X-Id", id)
	}); allocs != 0 {
		t.Fatalf("SetHeaderBytes allocs = %v, want 0", allocs)
	}
}

// TestSetHeaderBytesPipelined: values copied by SetHeaderBytes reach each
// response of a pipelined batch intact, though one buffer serves them all.
func TestSetHeaderBytesPipelined(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		fast := FastHandlerFunc(func(x *Context) bool {
			var scratch [16]byte
			v := append(scratch[:0], x.QueryBytes("v")...)
			x.SetHeaderBytes("X-Echo", v)
			x.WriteString(string(x.ResponseHeader("X-Echo")))
			return true
		})
		ts := startServer(t, append([]Option{WithFastHandler(fast)}, d.opts...)...)
		c, br := ts.dial(t)
		var sb strings.Builder
		for i := range 8 {
			fmt.Fprintf(&sb, "GET /?v=value%d HTTP/1.1\r\nHost: x\r\n\r\n", i)
		}
		_, _ = io.WriteString(c, sb.String())
		for i := range 8 {
			resp, body := readResp(t, br, "GET")
			want := fmt.Sprintf("value%d", i)
			if resp.Header.Get("X-Echo") != want || body != want {
				t.Fatalf("response %d: header %q body %q, want %q", i, resp.Header.Get("X-Echo"), body, want)
			}
		}
	})
}
