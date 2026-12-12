package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStrictForwardedHostRejectsBeforeDispatch(t *testing.T) {
	fail := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("invalid header reached handler") })
	rt := New(WithForwarded(PrivateRanges, WithStrictForwardedHost(), WithForwardedHost()))
	rt.Host("app.local").Handle("GET", "/", fail)
	rt.Host("*").Handle("GET", "/", fail)
	mw := ForwardedHeaders(PrivateRanges, WithStrictForwardedHost())(fail)
	for _, values := range [][]string{
		{"app.local", "app.local"}, {"", "app.local"}, {"tenant.example, app.local"}, {"app.local,"},
		{""}, {" \t"}, {"user@app.local"}, {"https://app.local"}, {"app.local/path"}, {"bad_label"},
		{"app.local:"}, {"app.local:00000"}, {"app.local:65536"}, {"app.local:000001"}, {"[::1]:0"},
	} {
		for name, h := range map[string]http.Handler{"router": rt, "middleware": mw} {
			req := fwdReq("[::ffff:10.0.0.1]:80", nil)
			req.Header["X-Forwarded-Host"] = values
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != 400 {
				t.Errorf("%s %q: got %d", name, values, rec.Code)
			}
		}
	}
}

func TestStrictForwardedHostTrust(t *testing.T) {
	for _, tc := range []struct {
		peer    string
		trusted []string
		values  []string
		want    string
	}{
		{"10.0.0.1:80", PrivateRanges, nil, "app.local"},
		{"10.0.0.1:80", PrivateRanges, []string{"SHOP.example.:65535"}, "SHOP.example.:65535"},
		{"[::ffff:10.0.0.1]:80", PrivateRanges, []string{"[::1]:443"}, "[::1]:443"},
		{"10.0.0.1:80", nil, []string{"admin.example"}, "app.local"},
		{"10.0.0.1:80", nil, []string{"bad host"}, "app.local"},
		{"invalid", PrivateRanges, []string{"admin.example"}, "app.local"},
		{"203.0.113.1:80", PrivateRanges, []string{"admin.example"}, "app.local"},
		{"203.0.113.1:80", PrivateRanges, []string{"bad host", "admin.example"}, "app.local"},
	} {
		req := fwdReq(tc.peer, map[string]string{"X-Forwarded-For": "10.0.0.1"})
		for _, v := range tc.values {
			req.Header.Add("X-Forwarded-Host", v)
		}
		got := runFwd(ForwardedHeaders(tc.trusted, WithStrictForwardedHost()), req)
		if got.host != tc.want || req.Host != "app.local" {
			t.Errorf("%s %q: got %q, original %q", tc.peer, tc.values, got.host, req.Host)
		}
	}
}
