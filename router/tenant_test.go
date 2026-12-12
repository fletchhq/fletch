package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestTenantHostsSetup(t *testing.T) {
	for _, raw := range []string{"nil resolver", "", "*", "bad_host", "admin.example:", "admin.example:65536"} {
		t.Run(raw, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("expected setup panic")
				}
			}()
			if raw == "nil resolver" {
				TenantHosts(nil)
				return
			}
			TenantHosts(func(context.Context, string) (context.Context, bool, error) { return nil, false, nil }, raw)
		})
	}
}

func TestTenantHosts(t *testing.T) {
	type key struct{}
	for _, tc := range []struct {
		raw, lookup string
		code        int
	}{
		{"Shop.Example.:65535", "shop.example", 200}, {"xn--caf-dma.example:1", "xn--caf-dma.example", 200},
		{"sub.admin.example", "sub.admin.example", 200}, {"admin.EXAMPLE:80", "", 404},
		{"192.0.2.1:443", "", 404}, {"[::1]:443", "", 404}, {"2001:db8::", "", 404},
		{"", "", 400}, {"bad..example", "", 400}, {"-bad.example", "", 400}, {"café.example", "", 400},
		{"app.example:", "", 400}, {"app.example:0", "", 400}, {"app.example:65536", "", 400},
		{"[::1]:", "", 400}, {"[::1]:99999", "", 400}, {"app.example:+1", "", 400},
		{"miss.example", "miss.example", 404}, {"down.example", "down.example", 503}, {"nil.example", "nil.example", 503},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			req := fwdReq("127.0.0.1:80", map[string]string{"X-Forwarded-Host": "spoof.example"})
			req.Host = tc.raw
			req = req.WithContext(t.Context())
			excluded := []string{"Admin.Example.:443"}
			calls := 0
			guard := TenantHosts(func(ctx context.Context, host string) (context.Context, bool, error) {
				calls++
				if host != tc.lookup || ctx != req.Context() {
					t.Errorf("unexpected resolver input: %q, %v", host, ctx)
				}
				switch host {
				case "miss.example":
					return nil, false, nil
				case "down.example":
					return nil, false, errors.New("private failure")
				case "nil.example":
					return nil, true, nil
				}
				return context.WithValue(ctx, key{}, host), true, nil
			}, excluded...)
			excluded[0] = "shop.example"
			rec := httptest.NewRecorder()
			called := false
			guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				if r.Host != tc.raw || r.Context().Value(key{}) != tc.lookup {
					t.Errorf("unexpected request: %s, %v", r.Host, r.Context())
				}
			})).ServeHTTP(rec, req)
			if calls > 1 || (calls == 1) != (tc.lookup != "") || called != (tc.code == 200) {
				t.Errorf("calls=%d downstream=%v", calls, called)
			}
			if req.Context().Value(key{}) != nil {
				t.Error("tenant leaked to original request")
			}
			if rec.Code != tc.code || strings.Contains(rec.Body.String(), "private") {
				t.Errorf("response=%d %q, want %d", rec.Code, rec.Body.String(), tc.code)
			}
		})
	}
}

func TestTenantHostsConcurrent(t *testing.T) {
	type key struct{}
	rt := New()
	guard := TenantHosts(func(ctx context.Context, host string) (context.Context, bool, error) {
		return context.WithValue(ctx, key{}, host), true, nil
	}, "admin.example")
	rt.Host("{site}.example", guard).Handle("GET", "/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Context().Value(key{}); got != r.PathValue("site")+".example" {
			t.Errorf("%s got tenant %v", r.Host, got)
		}
	}))
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			req := httptest.NewRequest("GET", "/", nil)
			req.Host = fmt.Sprintf("site%d.example", i)
			rec := httptest.NewRecorder()
			rt.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Errorf("%s: %d", req.Host, rec.Code)
			}
		})
	}
	wg.Wait()
}
