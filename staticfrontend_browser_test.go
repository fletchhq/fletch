package fletch_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/live/client"
	"github.com/fletchhq/fletch/router"
)

// TestBrowserSplitDeployCounter serves shells from a static site on
// localhost:A that join a backend on localhost:B, and counts in a real
// browser over a WebSocket and over SSE+POST.
func TestBrowserSplitDeployCounter(t *testing.T) {
	findChrome(t)
	siteLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	siteURL := "http://localhost:" + portOf(siteLn)
	app := splitApp(t, &fletch.StaticFrontend{Origins: []string{siteURL}, Credentials: true})

	var mu sync.Mutex
	seen := map[string]int{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := r.Method
		switch {
		case strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
			kind = "ws"
		case strings.Contains(r.Header.Get("Accept"), "text/event-stream"):
			kind = "sse"
		}
		if r.Header.Get("Origin") == siteURL {
			mu.Lock()
			seen[kind+" "+r.URL.Path]++
			mu.Unlock()
		}
		app.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(backend.Close)
	backendURL := "http://localhost:" + portOf(backend.Listener)

	shells := map[string]string{}
	for _, p := range []string{"/counter", "/counter-sse"} {
		ctx := router.WithExport(context.Background(), router.ExportInfo{SiteOrigin: siteURL, LiveBase: backendURL + fletch.LivePrefix, Credentials: true})
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil).WithContext(ctx))
		if rec.Code != 200 {
			t.Fatalf("export %s = %d", p, rec.Code)
		}
		shells[p] = rec.Body.String()
	}
	runtime := client.Handler()
	siteSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == client.Path() {
			runtime.ServeHTTP(w, r)
			return
		}
		if body, ok := shells[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, body)
			return
		}
		http.NotFound(w, r)
	})}
	go siteSrv.Serve(siteLn)
	t.Cleanup(func() { siteSrv.Close() })

	page := launchChrome(t)
	page.recordProblems()
	for _, tc := range []struct{ path, transport string }{{"/counter", "ws"}, {"/counter-sse", "sse"}} {
		page.call("Page.navigate", map[string]any{"url": siteURL + tc.path})
		page.waitFor(tc.path+" joined the backend", `document.querySelector("[data-f-live]")?.dataset.fState`, "live")
		page.eval(`document.getElementById("inc").click()`)
		page.waitFor(tc.path+" first click", `document.getElementById("n").textContent`, "1")
		page.eval(`document.getElementById("inc").click()`)
		page.waitFor(tc.path+" second click", `document.getElementById("n").textContent`, "2")
		mu.Lock()
		n := seen[tc.transport+" "+fletch.LivePrefix+tc.path]
		mu.Unlock()
		if n == 0 {
			t.Fatalf("%s: no cross-origin %s join reached the backend: %v", tc.path, tc.transport, seen)
		}
	}
	mu.Lock()
	events := seen["POST "+fletch.LivePrefix+"/counter-sse"]
	mu.Unlock()
	if events < 2 {
		t.Fatalf("SSE events posted cross-origin = %d, want 2: %v", events, seen)
	}
	if got := page.eval(`JSON.stringify(window.problems.filter((p) => !p.includes("WebSocket")))`); got != "[]" {
		t.Fatalf("page problems: %s", got)
	}
}

func portOf(ln net.Listener) string {
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}
