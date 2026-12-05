package fletch

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/httpengine"
	"github.com/fletchhq/fletch/router"
)

// TestFastServerHostRoutingParity serves one host table through a real
// httpengine server, with App.ServeFast first, and through App.Handler
// directly, and checks both give the same status, body, and headers.
func TestFastServerHostRoutingParity(t *testing.T) {
	routes := func(r *router.Router) {
		echo := func(label string) func(*router.Ctx, *fastNoInput) (string, error) {
			return func(c *router.Ctx, _ *fastNoInput) (string, error) {
				return label + " " + c.HostPattern() + " " + c.Host() + " site=" + c.Param("site"), nil
			}
		}
		router.GetText(r, "", "/shared", echo("root"))
		router.GetText(r.Host("admin.platform.com"), "", "/", echo("admin"))
		router.GetText(r.Host("{site}.platform.com"), "", "/", echo("site"))
		router.GetText(r.Host("*"), "", "/", echo("any"))
		r.Host("std.example").Handle(http.MethodGet, "/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "std")
		}))
	}
	for _, strict := range []bool{false, true} {
		a := New(WithAllowMemoryQueue(), WithRoutes(routes), WithRouterOptions(router.WithHostFallthrough(!strict)))
		var mu sync.Mutex
		fast := map[string]bool{}
		srv := httpengine.New(httpengine.WithHandler(a.Handler()), httpengine.WithFastHandler(httpengine.FastHandlerFunc(func(x *httpengine.Context) bool {
			ok := a.ServeFast(x)
			mu.Lock()
			fast[x.Host()+x.Path()] = ok
			mu.Unlock()
			return ok
		})))
		ln, err := httpengine.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Shutdown(t.Context()) })

		for _, tc := range []struct {
			name, proto, host, path string
			fast                    bool
		}{
			{"exact", "HTTP/1.1", "admin.platform.com", "/", true},
			{"exact mixed case with port", "HTTP/1.1", "Admin.Platform.com:8080", "/", true},
			{"param", "HTTP/1.1", "acme.platform.com", "/", true},
			{"catch-all", "HTTP/1.1", "shop.brand.com", "/", true},
			{"fallthrough", "HTTP/1.1", "acme.platform.com", "/shared", !strict},
			{"group miss", "HTTP/1.1", "acme.platform.com", "/missing", false},
			{"std route", "HTTP/1.1", "std.example", "/", false},
			{"invalid host", "HTTP/1.1", "bad_host.example", "/shared", false},
			{"missing host", "HTTP/1.0", "", "/shared", true},
			{"missing host miss", "HTTP/1.0", "", "/", false},
		} {
			name := tc.name
			if strict {
				name += " (strict)"
			}
			got := rawGet(t, ln.Addr().String(), tc.proto, tc.host, tc.path)

			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = tc.host
			if tc.proto == "HTTP/1.0" {
				req.Proto, req.ProtoMinor = "HTTP/1.0", 0
			}
			rec := httptest.NewRecorder()
			a.Handler().ServeHTTP(rec, req)
			want := rec.Result()
			wantBody, _ := io.ReadAll(want.Body)

			if got.status != want.StatusCode || got.body != string(wantBody) {
				t.Errorf("%s: engine %d %q, handler %d %q", name, got.status, got.body, want.StatusCode, wantBody)
			}
			if g, w := headerKeys(got.header), headerKeys(want.Header); g != w {
				t.Errorf("%s: engine headers %s, handler headers %s", name, g, w)
			}
			for _, k := range []string{"Content-Type", "Allow", "X-Content-Type-Options"} {
				if got.header.Get(k) != want.Header.Get(k) {
					t.Errorf("%s: %s engine %q, handler %q", name, k, got.header.Get(k), want.Header.Get(k))
				}
			}
			mu.Lock()
			served := fast[tc.host+tc.path]
			mu.Unlock()
			if served != tc.fast {
				t.Errorf("%s: served fast = %v, want %v", name, served, tc.fast)
			}
		}
	}
}

type rawResponse struct {
	status int
	header http.Header
	body   string
}

func rawGet(t *testing.T, addr, proto, host, path string) rawResponse {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	head := "GET " + path + " " + proto + "\r\n"
	if host != "" {
		head += "Host: " + host + "\r\n"
	}
	if _, err := io.WriteString(c, head+"Connection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return rawResponse{res.StatusCode, res.Header, string(b)}
}

// headerKeys lists the response header names a handler chose, leaving out
// the ones the server itself adds.
func headerKeys(h http.Header) string {
	var keys []string
	for k := range h {
		switch k {
		case "Date", "Content-Length", "Connection", "Server":
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}
