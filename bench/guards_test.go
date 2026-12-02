package bench

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	toggleDiffBudget = 100
	runtimeBudget    = 12 << 10
)

func TestGuardRouterMatchZeroAllocs(t *testing.T) {
	r := matchRouter()
	req := httptest.NewRequest("GET", "/tasks/42/comments/7", nil)
	w := newNopWriter()
	r.ServeHTTP(w, req)
	if got := testing.AllocsPerRun(100, func() { r.ServeHTTP(w, req) }); got != 0 {
		t.Fatalf("matching %s allocates %v times per request, want 0", matchPattern, got)
	}
}

func TestGuardToggleDiffPayloadUnder100B(t *testing.T) {
	c := newSSEClient(t)
	for range 4 {
		frame := c.toggle()
		if !strings.Contains(frame, `"t":"diff"`) {
			t.Fatalf("not a diff frame: %s", frame)
		}
		if len(frame) > toggleDiffBudget {
			t.Fatalf("toggle diff is %d bytes, over the %d-byte budget: %s", len(frame), toggleDiffBudget, frame)
		}
	}
}

func TestGuardClientRuntimeBrotliUnder12KiB(t *testing.T) {
	dir := filepath.Join("..", "live", "client")
	recorded, err := os.ReadFile(filepath.Join(dir, "runtime.size"))
	if err != nil {
		t.Fatal(err)
	}
	js, err := os.ReadFile(filepath.Join(dir, "runtime.js"))
	if err != nil {
		t.Fatal(err)
	}
	sum, size, ok := strings.Cut(strings.TrimSpace(string(recorded)), " ")
	n, err := strconv.Atoi(size)
	if !ok || err != nil {
		t.Fatalf("runtime.size = %q", recorded)
	}
	got := sha256.Sum256(js)
	if sum != hex.EncodeToString(got[:]) {
		t.Fatal("runtime.js changed since runtime.size was measured")
	}
	if n > runtimeBudget {
		t.Fatalf("runtime is %d bytes minified and brotli-compressed, over the %d-byte budget", n, runtimeBudget)
	}
}
