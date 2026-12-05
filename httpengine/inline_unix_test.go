//go:build darwin || linux

package httpengine

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestInlineHandlerSplitsBatch: in a pipelined batch the requests before
// the first refused one run on the loop, and that one and the rest run on
// a handoff goroutine, in order.
func TestInlineHandlerSplitsBatch(t *testing.T) {
	var mu sync.Mutex
	var onLoop []bool
	fast := FastHandlerFunc(func(x *Context) bool {
		mu.Lock()
		onLoop = append(onLoop, x.c.rc != nil && x.c.rc.onLoop)
		mu.Unlock()
		x.WriteString(x.Path())
		return true
	})
	ts := startServer(t, WithFastHandler(fast), withMixedInline(), WithWorkers(1))
	c, br := ts.dial(t)
	paths := []string{"/inline", "/inline", "/other", "/inline"}
	var sb strings.Builder
	for _, p := range paths {
		fmt.Fprintf(&sb, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", p)
	}
	if _, err := io.WriteString(c, sb.String()); err != nil {
		t.Fatal(err)
	}
	for i, p := range paths {
		if _, body := readResp(t, br, "GET"); body != p {
			t.Fatalf("response %d: %q, want %q", i, body, p)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []bool{true, true, false, false}; fmt.Sprint(onLoop) != fmt.Sprint(want) {
		t.Fatalf("served on the loop: %v, want %v", onLoop, want)
	}
}

func parkedWorkers(s *Server) int {
	s.mu.Lock()
	loops := s.loops
	s.mu.Unlock()
	n := 0
	for _, l := range loops {
		l.workers.mu.Lock()
		n += len(l.workers.idle)
		l.workers.mu.Unlock()
	}
	return n
}

// TestHandoffReusesGoroutines: batches served off the loop one after
// another reuse one parked goroutine, and a blocked one does not stop the
// next batch from getting a goroutine of its own.
func TestHandoffReusesGoroutines(t *testing.T) {
	block := make(chan struct{})
	fast := FastHandlerFunc(func(x *Context) bool {
		if x.Path() == "/block" {
			<-block
		}
		x.WriteString("ok")
		return true
	})
	ts := startServer(t, WithFastHandler(fast), WithWorkers(1))
	c, br := ts.dial(t)
	for range 5 {
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		readResp(t, br, "GET")
	}
	deadline := time.Now().Add(2 * time.Second)
	for parkedWorkers(ts.srv) != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := parkedWorkers(ts.srv); n != 1 {
		t.Fatalf("%d parked handoff goroutines after 5 serial batches, want 1", n)
	}
	b, _ := ts.dial(t)
	_, _ = io.WriteString(b, "GET /block HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(50 * time.Millisecond)
	_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if _, body := readResp(t, br, "GET"); body != "ok" {
		t.Fatalf("batch beside a blocked one: %q", body)
	}
	close(block)
}

func TestHandoffPoolExpireAndStop(t *testing.T) {
	var p handoffPool
	now := time.Now()
	old := &handoffWorker{next: make(chan *conn, 1)}
	recent := &handoffWorker{next: make(chan *conn, 1)}
	p.park(old, now.Add(-2*handoffIdle))
	p.park(recent, now)
	p.expire(now)
	if len(p.idle) != 1 || p.idle[0] != recent || len(old.next) != 1 {
		t.Fatalf("expire left %d idle, old told to exit: %v", len(p.idle), len(old.next) == 1)
	}
	if w := p.get(); w != recent || p.get() != nil {
		t.Fatal("get did not return the parked goroutine once")
	}
	p.park(recent, now)
	p.stop()
	if len(recent.next) != 1 || p.park(recent, now) {
		t.Fatal("stop did not end parked goroutines and refuse new ones")
	}
}
