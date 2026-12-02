package live_test

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestForgedStaleAndCrossSessionRefsNeverRun(t *testing.T) {
	h := newHarness(t)
	_, sidA, fp := h.deadRender()
	_, sidB, _ := h.deadRender()
	a := h.join(map[string]any{"sid": sidA, "fp": fp})
	b := h.join(map[string]any{"sid": sidB, "fp": fp})
	h.recv(a)
	h.recv(b)

	for i, ref := range []string{"nope", "h99", "1.k999.h0", "Inc", "", "1.k1.h0.h0"} {
		h.send(a, map[string]any{"t": "evt", "ref": 10 + i, "h": ref})
		if f := h.recv(a); !strings.Contains(f, `"code":"W6004"`) {
			t.Fatalf("forged ref %q: %s", ref, f)
		}
	}

	h.send(a, map[string]any{"t": "evt", "ref": 1, "h": "1.k1.h0"})
	if f := h.recv(a); !strings.Contains(f, `"t":"diff"`) {
		t.Fatalf("live row ref: %s", f)
	}
	h.send(a, map[string]any{"t": "evt", "ref": 2, "h": "h2"})
	h.recv(a)
	h.send(a, map[string]any{"t": "evt", "ref": 3, "h": "1.k1.h0"})
	if f := h.recv(a); !strings.Contains(f, `"code":"W6004"`) {
		t.Fatalf("ref of a row removed by the last render still ran: %s", f)
	}
	// Row 1.k1.h0 is still bound in session B, while absent from session A:
	// session A cannot invoke it (W6004 above), and session B can still invoke its own.
	h.send(b, map[string]any{"t": "evt", "ref": 5, "h": "1.k1.h0"})
	if f := h.recv(b); !strings.Contains(f, `"t":"diff"`) {
		t.Fatalf("session B row ref should remain bound: %s", f)
	}
	// Sending a ref bound only in B (1.k1.h0) on A still returns W6004.
	h.send(a, map[string]any{"t": "evt", "ref": 6, "h": "1.k1.h0"})
	if f := h.recv(a); !strings.Contains(f, `"code":"W6004"`) {
		t.Fatalf("ref bound only in session B resolved on session A: %s", f)
	}

	h.send(a, map[string]any{"t": "evt", "ref": 4, "h": "h0"})
	h.recv(a)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, f, err := b.Read(ctx); err == nil {
		t.Fatalf("an event on session A reached session B: %s", f)
	}
}
