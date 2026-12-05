package httpengine

import (
	"io"
	"net/http"
	"testing"
	"time"
)

// mixedInline takes the non-blocking /fast routes of testFast inline and
// leaves every other request to a handoff goroutine.
type mixedInline struct{ FastHandler }

func (mixedInline) InlineFast(x *Context) bool {
	switch x.Path() {
	case "/fast", "/fast/json", "/fast/status", "/inline":
		return true
	}
	return false
}

// withMixedInline makes the configured FastHandler an InlineHandler.
func withMixedInline() Option {
	return func(c *config) {
		if c.fast != nil {
			c.fast = mixedInline{c.fast}
		}
	}
}

// TestInlineHandlerKeepsBlockingOffLoop: with one event loop, a refused
// request that blocks does not hold up inline requests on other
// connections.
func TestInlineHandlerKeepsBlockingOffLoop(t *testing.T) {
	block := make(chan struct{})
	fast := FastHandlerFunc(func(x *Context) bool {
		if x.Path() == "/block" {
			<-block
		}
		x.WriteString("ok")
		return true
	})
	ts := startServer(t, WithFastHandler(fast), withMixedInline(), WithWorkers(1), WithHandler(http.NotFoundHandler()))
	defer close(block)
	c1, _ := ts.dial(t)
	_, _ = io.WriteString(c1, "GET /block HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(50 * time.Millisecond)
	for range 4 {
		c, br := ts.dial(t)
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.WriteString(c, "GET /inline HTTP/1.1\r\nHost: x\r\n\r\n")
		if _, body := readResp(t, br, "GET"); body != "ok" {
			t.Fatalf("inline request: %q", body)
		}
	}
}
