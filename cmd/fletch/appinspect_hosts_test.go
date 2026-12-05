package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

const hostsAppMain = `package main

import (
	"net/http"
	"os"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"
)

func main() {
	h := http.NotFoundHandler()
	app := fletch.New(
		fletch.WithRouterOptions(router.WithHostFallthrough(false), router.WithForwarded(router.PrivateRanges, router.WithForwardedProto())),
		fletch.WithRoutes(func(r *router.Router) {
			r.Host("{site}.example.com").Handle(http.MethodGet, "/", h, router.WithName("site"))
			r.Host("admin.example.com").Handle(http.MethodGet, "/", h, router.WithName("admin"))
			r.Handle(http.MethodGet, "/_fletch/tls/ask", h)
		}),
	)
	if app.HandleInspectFlag(os.Args[1:], os.Stdout) {
		return
	}
	http.ListenAndServe(os.Getenv("FLETCH_ADDR"), app.Handler())
}
`

func TestRunAxInspectHosts(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": hostsAppMain})

	out, errOut, code := axInspectCLI(t, "hosts", "--json")
	var h ax.HostsInspect
	if code != 0 || json.Unmarshal([]byte(out), &h) != nil {
		t.Fatalf("hosts --json: exit %d %s\n%s", code, errOut, out)
	}
	if len(h.Groups) != 2 || h.Groups[0].Pattern != "admin.example.com" || h.Groups[1].Pattern != "{site}.example.com" ||
		h.Fallthrough || !h.Forwarded.Enabled || !h.Forwarded.Proto || !h.Ask.Registered || !h.Ask.HostAgnostic {
		t.Fatalf("hosts = %+v", h)
	}

	text, _, code := axInspectCLI(t, "hosts")
	for _, want := range []string{"1. admin.example.com", "2. {site}.example.com", "fallthrough: false", "forwarded: proto=true host=false", "registered, host-agnostic"} {
		if code != 0 || !strings.Contains(text, want) {
			t.Errorf("hosts text lacks %q:\n%s", want, text)
		}
	}

	out, _, _ = axInspectCLI(t, "routes", "--json")
	var routes []ax.RouteInfo
	if json.Unmarshal([]byte(out), &routes) != nil {
		t.Fatalf("routes: %s", out)
	}
	hosts := map[string]string{}
	for _, r := range routes {
		hosts[r.Name] = r.Host
	}
	if hosts["site"] != "{site}.example.com" || hosts["admin"] != "admin.example.com" {
		t.Errorf("route hosts = %v", hosts)
	}
	if text, _, _ := axInspectCLI(t, "routes"); !strings.Contains(text, "admin.example.com") {
		t.Errorf("routes text lacks host:\n%s", text)
	}
}

func TestRunAxInspectHostsHostBlind(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": inspectAppMain})
	out, _, code := axInspectCLI(t, "hosts", "--json")
	var h ax.HostsInspect
	if code != 0 || json.Unmarshal([]byte(out), &h) != nil || h.Enabled || !h.Fallthrough || len(h.Groups) != 0 || h.Ask.Registered {
		t.Fatalf("hosts = %+v\n%s", h, out)
	}
	if text, _, _ := axInspectCLI(t, "hosts"); !strings.Contains(text, "no Host groups") {
		t.Errorf("text:\n%s", text)
	}
	if out, _, _ := axInspectCLI(t, "routes", "--json"); strings.Contains(out, `"host"`) {
		t.Errorf("host-blind routes carry host:\n%s", out)
	}
}
