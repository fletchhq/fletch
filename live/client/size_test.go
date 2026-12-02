package client

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
)

// runtime.size is "<sha256 of runtime.js> <brotli bytes>", measured by the
// sizecheck module on the esbuild-minified runtime.
//
//go:embed runtime.size
var recordedSize string

const sizeBudget = 12 << 10

func TestRuntimeSizeBudget(t *testing.T) {
	sum, size, ok := strings.Cut(strings.TrimSpace(recordedSize), " ")
	n, err := strconv.Atoi(size)
	if !ok || err != nil {
		t.Fatalf("runtime.size = %q", recordedSize)
	}
	got := sha256.Sum256(source)
	if sum != hex.EncodeToString(got[:]) {
		t.Fatal("runtime.js changed since runtime.size was measured: run go test -update in live/client/sizecheck")
	}
	if n > sizeBudget {
		t.Fatalf("runtime is %d bytes minified and brotli-compressed, over the %d-byte budget", n, sizeBudget)
	}
	t.Logf("runtime: %d bytes minified + brotli (budget %d)", n, sizeBudget)
}
