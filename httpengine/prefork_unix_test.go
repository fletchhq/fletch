//go:build darwin || linux

package httpengine

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	preforkModeEnv = "HTTPENGINE_TEST_PREFORK_MODE"
	preforkAddrEnv = "HTTPENGINE_TEST_PREFORK_ADDR"
)

// TestPreforkWorkerProcess is not a test of its own: the prefork tests run
// the test binary as their workers, and this is what a worker does.
func TestPreforkWorkerProcess(t *testing.T) {
	mode := os.Getenv(preforkModeEnv)
	if mode == "" || os.Getenv(PreforkWorkerEnv) == "" {
		t.Skip("run as a prefork worker only")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	if worker, err := Prefork(ctx, 2); !worker || err != nil {
		t.Fatalf("Prefork in a worker: %v %v", worker, err)
	}
	id := os.Getenv(PreforkWorkerEnv)
	if mode == "fail" && id == "2" {
		os.Exit(3)
	}
	ln, err := Listen("tcp", os.Getenv(preforkAddrEnv))
	if err != nil {
		t.Fatal(err)
	}
	srv := New(WithFastHandler(FastHandlerFunc(func(x *Context) bool {
		x.WriteString("worker " + id)
		return true
	})))
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	if err := srv.Serve(ln); !errors.Is(err, ErrServerClosed) {
		t.Fatal(err)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func runWorkers(t *testing.T, ctx context.Context, mode string, n int) (addr string, done <-chan error) {
	t.Helper()
	addr = freeAddr(t)
	t.Setenv(preforkModeEnv, mode)
	t.Setenv(preforkAddrEnv, addr)
	ch := make(chan error, 1)
	go func() { ch <- superviseWorkers(ctx, n, []string{os.Args[0], "-test.run=^TestPreforkWorkerProcess$"}) }()
	return addr, ch
}

// TestPreforkSupervisesWorkers: the workers share one port, and when the
// context ends they get SIGTERM, shut down, and Prefork returns nil.
func TestPreforkSupervisesWorkers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, done := runWorkers(t, ctx, "serve", 2)
	deadline := time.Now().Add(20 * time.Second)
	var body string
	for time.Now().Before(deadline) {
		res, err := http.Get("http://" + addr + "/")
		if err == nil {
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			body = string(b)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.HasPrefix(body, "worker ") {
		t.Fatalf("no worker answered on %s: %q", addr, body)
	}
	if runtime.GOOS == "linux" {
		seen := map[string]bool{}
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		for i := 0; i < 500 && len(seen) < 2; i++ {
			res, err := client.Get("http://" + addr + "/")
			if err != nil {
				continue
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			seen[string(b)] = true
		}
		if len(seen) < 2 {
			t.Errorf("connections reached only %v; SO_REUSEPORT did not spread them", seen)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Prefork after the context ended: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("workers did not stop after SIGTERM")
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Fatal("a worker still listens after Prefork returned")
	}
}

// TestPreforkStopsAllWhenOneExits: a worker that exits on its own stops
// the others, and Prefork reports it.
func TestPreforkStopsAllWhenOneExits(t *testing.T) {
	_, done := runWorkers(t, context.Background(), "fail", 2)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "worker 2 exited") {
			t.Fatalf("Prefork error %v, want worker 2's exit", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Prefork did not return after a worker exited")
	}
}

func TestPreforkServesInOneProcessWhenItCannotSpread(t *testing.T) {
	if os.Getenv(PreforkWorkerEnv) != "" {
		t.Skip("running as a worker")
	}
	if worker, err := Prefork(context.Background(), 1); !worker || err != nil {
		t.Fatalf("Prefork(1): %v %v", worker, err)
	}
	if runtime.GOOS != "linux" {
		if worker, err := Prefork(context.Background(), 4); !worker || err != nil {
			t.Fatalf("Prefork(4) off Linux: %v %v", worker, err)
		}
	}
}
