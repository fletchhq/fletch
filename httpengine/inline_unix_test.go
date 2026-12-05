//go:build darwin || linux

package httpengine

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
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
