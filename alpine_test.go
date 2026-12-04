package fletch_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/alpine"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/router"
)

func alpineApp(opts ...fletch.Option) *fletch.App {
	return fletch.New(append(opts, fletch.WithRoutes(func(r *router.Router) {
		fletch.MountLive(r, "std", "/page", func() live.Component { return &standardView{} })
	}))...)
}

func serve(h http.Handler, path string) (int, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

// TestWithoutAlpineNothingIsServed: an app that does not opt in mounts no
// Alpine route, reports no alpine subsystem, and writes no signal names.
func TestWithoutAlpineNothingIsServed(t *testing.T) {
	app := alpineApp()
	if app.Alpine() != nil {
		t.Fatal("Alpine() without WithAlpine")
	}
	for _, r := range app.Router().RouteTable() {
		if strings.HasPrefix(r.Path, alpine.Prefix) {
			t.Errorf("route %s mounted without WithAlpine", r.Path)
		}
	}
	for _, p := range alpine.New(alpine.Standard()).Paths() {
		if code, _ := serve(app.Handler(), p); code != http.StatusNotFound {
			t.Errorf("GET %s = %d without WithAlpine", p, code)
		}
	}
	if _, ok := app.Inspect().Subsystems["alpine"]; ok {
		t.Error("alpine subsystem reported without WithAlpine")
	}
	if _, body := serve(app.Handler(), "/page"); strings.Contains(body, "data-f-signals") || !strings.Contains(body, "data-f-live") {
		t.Errorf("dead render:\n%s", body)
	}
}

func TestWithAlpineServesTheBundle(t *testing.T) {
	app := alpineApp(fletch.WithAlpine())
	paths := app.Alpine().Paths()
	if len(paths) != 2 {
		t.Fatalf("paths = %v", paths)
	}
	for _, p := range paths {
		if code, body := serve(app.Handler(), p); code != 200 || body == "" {
			t.Errorf("GET %s = %d", p, code)
		}
	}
	std := alpine.New(alpine.Standard()).Paths()[2]
	if code, _ := serve(app.Handler(), std); code != http.StatusNotFound {
		t.Errorf("standard build served without alpine.Standard(): %d", code)
	}
	sub := app.Inspect().Subsystems["alpine"]
	if sub.Provider != "alpinejs" || sub.Settings["version"] != alpine.Version || sub.Settings["mode"] != "csp" || sub.Settings["paths"] != strings.Join(paths, " ") {
		t.Errorf("inspect: %+v", sub)
	}
	if _, body := serve(app.Handler(), "/page"); !strings.Contains(body, `data-f-signals="{&#34;Open&#34;:0}"`) {
		t.Errorf("signal names missing:\n%s", body)
	}

	std2 := alpineApp(fletch.WithAlpine(alpine.Standard()))
	if got := std2.Inspect().Subsystems["alpine"].Settings["mode"]; got != "standard" {
		t.Errorf("standard mode = %s", got)
	}
	if code, _ := serve(std2.Handler(), std); code != 200 {
		t.Errorf("standard build with alpine.Standard(): %d", code)
	}
}

// TestAlpineLinksOnlyWhenEnabled builds two app binaries, without and with
// WithAlpine: only the second contains the Alpine builds and the plugin.
func TestAlpineLinksOnlyWhenEnabled(t *testing.T) {
	if testing.Short() {
		t.Skip("builds two binaries")
	}
	markers := []string{"Alpine Expression Error", "$fletch: the element is not inside a Live root"}
	for _, c := range []struct {
		dir  string
		want bool
	}{{"off", false}, {"on", true}} {
		out := filepath.Join(t.TempDir(), c.dir)
		cmd := exec.Command("go", "build", "-o", out, "./testdata/alpinebytes/"+c.dir)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", c.dir, err, b)
		}
		bin, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range markers {
			if got := bytes.Contains(bin, []byte(m)); got != c.want {
				t.Errorf("%s binary contains %q = %v, want %v", c.dir, m, got, c.want)
			}
		}
	}
}
