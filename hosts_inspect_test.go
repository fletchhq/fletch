package fletch

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/router"
)

func hostApp(opts ...router.Option) *App {
	return New(WithRouterOptions(opts...), WithRoutes(func(r *router.Router) {
		h := http.NotFoundHandler()
		r.Handle(http.MethodGet, "/healthz", h)
		r.Host("admin.example.com").Handle(http.MethodGet, "/dash", h, router.WithName("dash"))
		r.Host("{site}.example.com").Handle(http.MethodGet, "/", h, router.WithName("site.home"))
		r.Host("{site}.example.com").Handle(http.MethodGet, "/dash", h)
		r.Host("*").Handle(http.MethodGet, "/", h)
	}))
}

func TestRoutesCommandHostBlindHasNoHostColumn(t *testing.T) {
	out, _, err := runApp(t, cliApp(), "routes")
	if err != nil || strings.Contains(out, "HOST") {
		t.Fatalf("routes: %v\n%s", err, out)
	}
	out, _, err = runApp(t, cliApp(), "routes", "--json")
	if err != nil || strings.Contains(out, `"host"`) {
		t.Fatalf("routes --json: %v\n%s", err, out)
	}
}

func TestRoutesCommandHostColumn(t *testing.T) {
	out, _, err := runApp(t, hostApp(), "routes")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HOST", "admin.example.com", "{site}.example.com", "*"} {
		if !strings.Contains(out, want) {
			t.Errorf("routes output lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "/healthz") {
		t.Errorf("root route missing:\n%s", out)
	}
}

func TestRoutesCommandHostFilter(t *testing.T) {
	tests := []struct {
		host string
		want []string
		not  []string
	}{
		{"admin.example.com", []string{"admin.example.com", "/healthz"}, []string{"{site}", " * "}},
		{"Admin.Example.com:8443", []string{"admin.example.com"}, []string{"{site}"}},
		{"acme.example.com", []string{"{site}.example.com", "/healthz"}, []string{"admin.example.com"}},
		{"brand.net", []string{"/healthz", "*"}, []string{"admin.example.com", "{site}"}},
	}
	for _, tt := range tests {
		out, _, err := runApp(t, hostApp(), "routes", "--host", tt.host, "--json")
		if err != nil {
			t.Fatalf("%s: %v", tt.host, err)
		}
		var routes []ax.RouteInfo
		if err := json.Unmarshal([]byte(out), &routes); err != nil {
			t.Fatal(err)
		}
		var got strings.Builder
		for _, r := range routes {
			got.WriteString(r.Host + " " + r.Pattern + "\n")
		}
		for _, w := range tt.want {
			if !strings.Contains(got.String(), strings.TrimSpace(w)) {
				t.Errorf("%s: lacks %q:\n%s", tt.host, w, got.String())
			}
		}
		for _, n := range tt.not {
			if strings.Contains(got.String(), strings.TrimSpace(n)) {
				t.Errorf("%s: has %q:\n%s", tt.host, n, got.String())
			}
		}
	}
	if _, _, err := runApp(t, hostApp(), "routes", "--host", "bad host"); err == nil {
		t.Error("invalid --host did not fail")
	}
}

func TestRoutesCommandHostFilterStrict(t *testing.T) {
	out, _, err := runApp(t, hostApp(router.WithHostFallthrough(false)), "routes", "--host", "admin.example.com", "--json")
	if err != nil || strings.Contains(out, "/healthz") {
		t.Fatalf("strict group still lists root routes: %v\n%s", err, out)
	}
}

func TestInspectHostsSection(t *testing.T) {
	a := hostApp(router.WithHostFallthrough(false), router.WithForwarded(router.PrivateRanges, router.WithForwardedProto()))
	var h ax.HostsInspect
	if err := json.Unmarshal(inspectFlag(t, a, "hosts"), &h); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, g := range h.Groups {
		order = append(order, g.Kind+":"+g.Pattern)
	}
	if got := strings.Join(order, ","); got != "exact:admin.example.com,param:{site}.example.com,any:*" {
		t.Errorf("precedence = %s", got)
	}
	if !h.Enabled || h.Fallthrough || !h.Forwarded.Enabled || !h.Forwarded.Proto || h.Forwarded.Host || len(h.Forwarded.Trusted) != len(router.PrivateRanges) {
		t.Errorf("hosts = %+v", h)
	}
	if h.Ask.Registered || !h.Ask.HostAgnostic || h.Ask.Path != "/_fletch/tls/ask" {
		t.Errorf("ask = %+v", h.Ask)
	}
	if h.Groups[1].Routes != 2 {
		t.Errorf("param group routes = %d", h.Groups[1].Routes)
	}
}

func TestInspectHostsAskRegistration(t *testing.T) {
	h := http.NotFoundHandler()
	root := New(WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/_fletch/tls/ask", h)
		r.Host("a.example.com").Handle(http.MethodGet, "/", h)
	}))
	var got ax.HostsInspect
	if err := json.Unmarshal(inspectFlag(t, root, "hosts"), &got); err != nil || !got.Ask.Registered || !got.Ask.HostAgnostic {
		t.Fatalf("root ask = %+v %v", got.Ask, err)
	}
	hosted := New(WithRoutes(func(r *router.Router) {
		r.Host("a.example.com").Handle(http.MethodGet, "/_fletch/tls/ask", h)
	}))
	if err := json.Unmarshal(inspectFlag(t, hosted, "hosts"), &got); err != nil || !got.Ask.Registered || got.Ask.HostAgnostic || got.Ask.Host != "a.example.com" {
		t.Fatalf("hosted ask = %+v %v", got.Ask, err)
	}
}

func TestInspectHostBlindReportOmitsHosts(t *testing.T) {
	a := New()
	if a.Inspect().Hosts != nil {
		t.Error("host-blind report has hosts")
	}
	var h ax.HostsInspect
	if err := json.Unmarshal(inspectFlag(t, a, "hosts"), &h); err != nil || h.Enabled || !h.Fallthrough || h.Groups == nil {
		t.Errorf("hosts = %+v %v", h, err)
	}
}
