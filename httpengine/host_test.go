package httpengine

import (
	"fmt"
	"io"
	"net/http"
	"testing"
)

// TestContextHostMatchesAdapter checks that Context.Host returns what the
// net/http adapter puts in Request.Host for the same request.
func TestContextHostMatchesAdapter(t *testing.T) {
	fast := FastHandlerFunc(func(x *Context) bool {
		if x.Path() != "/fast" {
			return false
		}
		x.WriteString("host=" + x.Host())
		return true
	})
	std := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "host="+r.Host)
	})
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()
		ts := startServer(t, append([]Option{WithHandler(std), WithFastHandler(fast)}, d.opts...)...)
		for _, tc := range []struct {
			name, target, proto, host, want string
		}{
			{"header", "%s", "HTTP/1.1", "Host: Acme.Example.com:8080\r\n", "host=Acme.Example.com:8080"},
			{"http/1.0 no host", "%s", "HTTP/1.0", "", "host="},
			{"absolute-form no host", "http://abs.example%s", "HTTP/1.0", "", "host=abs.example"},
			{"absolute-form and header", "http://abs.example%s", "HTTP/1.1", "Host: hdr.example\r\n", "host=hdr.example"},
		} {
			for _, path := range []string{"/fast", "/std"} {
				c, br := ts.dial(t)
				target := fmt.Sprintf(tc.target, path)
				_, _ = io.WriteString(c, "GET "+target+" "+tc.proto+"\r\n"+tc.host+"\r\n")
				resp, body := readResp(t, br, "GET")
				if resp.StatusCode != 200 || body != tc.want {
					t.Errorf("%s %s: %d %q, want %q", tc.name, path, resp.StatusCode, body, tc.want)
				}
			}
		}
	})
}
