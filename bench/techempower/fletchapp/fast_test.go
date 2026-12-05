package fletchapp_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/bench/techempower/fletchapp"
	"github.com/fletchhq/fletch/httpengine"
)

// TestEveryWorkloadServesFast serves the app with httpengine and checks
// that all seven workloads take App.ServeFast, with the headers TFB
// requires, and that plaintext and json match the net/http path byte for
// byte.
func TestEveryWorkloadServesFast(t *testing.T) {
	store := fletchapp.NewMemStore()
	app := fletchapp.New(store)
	if err := fletchapp.WarmCache(context.Background(), app, store); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	fast := map[string]bool{}
	srv := httpengine.New(httpengine.WithServerName("Fletch"), httpengine.WithHandler(app.Handler()),
		httpengine.WithFastHandler(httpengine.FastHandlerFunc(func(x *httpengine.Context) bool {
			ok := app.ServeFast(x)
			mu.Lock()
			fast[x.Path()] = ok
			mu.Unlock()
			return ok
		})))
	ln, err := httpengine.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Shutdown(context.Background()) })
	base := "http://" + ln.Addr().String()
	slow := newHandler(t)

	for _, tc := range []struct{ target, ctype string }{
		{"/plaintext", "text/plain"},
		{"/json", "application/json"},
		{"/db", "application/json"},
		{"/queries?queries=5", "application/json"},
		{"/updates?queries=5", "application/json"},
		{"/fortunes", "text/html; charset=utf-8"},
		{"/cached-worlds?count=7", "application/json"},
	} {
		res, err := http.Get(base + tc.target)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		path, _, _ := strings.Cut(tc.target, "?")
		mu.Lock()
		served := fast[path]
		mu.Unlock()
		if !served {
			t.Errorf("%s did not take the fast path", tc.target)
		}
		if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), tc.ctype) ||
			res.Header.Get("Server") != "Fletch" || res.Header.Get("Date") == "" || res.ContentLength != int64(len(body)) {
			t.Errorf("%s: %d %v", tc.target, res.StatusCode, res.Header)
		}
		if path == "/plaintext" || path == "/json" {
			if want := get(t, slow, tc.target, tc.ctype); string(body) != want {
				t.Errorf("%s: fast body %q, net/http body %q", tc.target, body, want)
			}
		}
	}
}

// TestOnlyNonBlockingRoutesAreInline: /plaintext and /json run on the event
// loops; every route that reads the database or the cache stays off them.
func TestOnlyNonBlockingRoutesAreInline(t *testing.T) {
	app := fletchapp.New(fletchapp.NewMemStore())
	want := map[string]bool{"/plaintext": true, "/json": true, "/db": false, "/queries": false, "/updates": false, "/fortunes": false, "/cached-worlds": false}
	for _, r := range app.Router().RouteTable() {
		if inline, ok := want[r.Path]; ok && r.Inline != inline {
			t.Errorf("%s: inline %v, want %v", r.Path, r.Inline, inline)
		}
	}
}
