//go:build darwin || linux

package httpengine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"
)

func loopConns(s *Server) int {
	s.mu.Lock()
	loops := s.loops
	s.mu.Unlock()
	n := 0
	for _, l := range loops {
		l.mu.Lock()
		n += len(l.conns)
		l.mu.Unlock()
	}
	return n
}

// TestLoopWatchKeepsConnOnLoop: a handler off the loop that asks for Done
// and returns, as database drivers do on every query, leaves its connection
// on the event loop, and the connection serves the next request.
func TestLoopWatchKeepsConnOnLoop(t *testing.T) {
	fast := func(x *Context) bool {
		ctx, cancel := context.WithCancel(x.Context())
		defer cancel()
		select {
		case <-ctx.Done():
			x.SetStatus(http.StatusGone)
		default:
			x.WriteString("ok " + x.RawQuery())
		}
		return true
	}
	ts := startServer(t, WithFastHandler(FastHandlerFunc(fast)), WithHandler(http.NotFoundHandler()))
	c, br := ts.dial(t)
	for i, q := range []string{"1", "2", "3"} {
		_, _ = io.WriteString(c, "GET /?"+q+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if _, body := readResp(t, br, "GET"); body != "ok "+q {
			t.Fatalf("request %d: %q", i, body)
		}
	}
	_, _ = io.WriteString(c, "GET /?4 HTTP/1.1\r\nHost: x\r\n\r\nGET /?5 HTTP/1.1\r\nHost: x\r\n\r\n")
	for _, q := range []string{"4", "5"} {
		if _, body := readResp(t, br, "GET"); body != "ok "+q {
			t.Fatalf("pipelined %s: %q", q, body)
		}
	}
	if n := loopConns(ts.srv); n != 1 {
		t.Fatalf("%d connections on the event loops, want 1: Done detached it", n)
	}
}

// TestLoopWatchSurvivesDetach: a handler that asks for Done and then
// streams, which moves the connection off the loop, still sees the client
// go away.
func TestLoopWatchSurvivesDetach(t *testing.T) {
	got := make(chan error, 1)
	flushed := make(chan struct{})
	fast := func(x *Context) bool {
		ctx := x.Context()
		done := ctx.Done()
		w := x.ResponseWriter()
		_, _ = io.WriteString(w, "part")
		w.(http.Flusher).Flush()
		close(flushed)
		select {
		case <-done:
			got <- ctx.Err()
		case <-time.After(5 * time.Second):
			got <- errors.New("not canceled")
		}
		return true
	}
	ts := startServer(t, WithFastHandler(FastHandlerFunc(fast)), WithHandler(http.NotFoundHandler()))
	c, _ := ts.dial(t)
	_, _ = io.WriteString(c, "GET /stream HTTP/1.1\r\nHost: x\r\n\r\n")
	<-flushed
	c.Close()
	select {
	case err := <-got:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("context error %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("not canceled within 2s after the connection left the loop")
	}
}
