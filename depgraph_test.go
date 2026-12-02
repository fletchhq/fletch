package fletch_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The module graph rules of the blueprint (3.1), checked
// with the go command in module mode so go.work cannot hide a missing or
// forbidden requirement.

const root = "github.com/fletchhq/fletch"

type listedPkg struct {
	path, module string
	std          bool
	imports      []string
}

func goCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("go %s in %s: %v\n%s", strings.Join(args, " "), dir, err, stderr)
	}
	return string(out)
}

// deps lists the packages matched by patterns and everything they import.
func deps(t *testing.T, dir string, withTests bool, patterns ...string) []listedPkg {
	t.Helper()
	args := []string{"-deps", "-f", "{{.ImportPath}}|{{.Standard}}|{{with .Module}}{{.Path}}{{end}}|{{join .Imports \",\"}}"}
	if withTests {
		args = append(args, "-test")
	}
	out := goCmd(t, dir, append(append([]string{"list"}, args...), patterns...)...)
	var pkgs []listedPkg
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 4 {
			continue
		}
		path, _, _ := strings.Cut(f[0], " ")
		p := listedPkg{path: path, std: f[1] == "true", module: f[2]}
		if f[3] != "" {
			p.imports = strings.Split(f[3], ",")
		}
		pkgs = append(pkgs, p)
	}
	if len(pkgs) == 0 {
		t.Fatalf("go list -deps in %s listed nothing", dir)
	}
	return pkgs
}

func isFletch(path string) bool { return path == root || strings.HasPrefix(path, root+"/") }

func modulePath(t *testing.T, dir string) string {
	t.Helper()
	return strings.TrimSpace(goCmd(t, dir, "list", "-m"))
}

func requiredModules(t *testing.T, dir string) []string {
	t.Helper()
	return strings.Fields(goCmd(t, dir, "list", "-m", "-f", "{{.Path}}", "all"))
}

// TestStdlibOnlyLeaves: crest (all of crest, crest/ast, crest/plugin,
// crest/slot), router, assets, ax, storage, cache, mail, and pubsub need
// nothing outside the standard library and import no other Fletch module,
// tests included.
func TestStdlibOnlyLeaves(t *testing.T) {
	for _, dir := range []string{"crest", "router", "assets", "ax", "storage", "cache", "mail", "pubsub"} {
		t.Run(dir, func(t *testing.T) {
			self := modulePath(t, dir)
			if mods := requiredModules(t, dir); !slices.Equal(mods, []string{self}) {
				t.Errorf("%s requires other modules: %v", self, mods[1:])
			}
			for _, p := range deps(t, dir, true, "./...") {
				if !p.std && p.module != self {
					t.Errorf("%s depends on %s (module %q)", self, p.path, p.module)
				}
			}
		})
	}
}

// TestNoCrossFletchLeaves: images, auth, quiver, and data import no other
// Fletch module, tests included. They may use their own pure-Go external
// dependencies (x/crypto, x/image, and so on).
func TestNoCrossFletchLeaves(t *testing.T) {
	for _, dir := range []string{"images", "auth", "quiver", "data"} {
		t.Run(dir, func(t *testing.T) {
			self := modulePath(t, dir)
			for _, m := range requiredModules(t, dir) {
				if isFletch(m) && m != self {
					t.Errorf("%s requires %s", self, m)
				}
			}
			for _, p := range deps(t, dir, true, "./...") {
				if isFletch(p.path) && p.module != self {
					t.Errorf("%s depends on %s (module %q)", self, p.path, p.module)
				}
			}
		})
	}
}

// TestLiveImportsOnlyCrestSlot: from Fletch, live may import crest/slot and
// nothing else.
func TestLiveImportsOnlyCrestSlot(t *testing.T) {
	self := modulePath(t, "live")
	for _, m := range requiredModules(t, "live") {
		if isFletch(m) && m != self && m != root+"/crest" {
			t.Errorf("live requires %s", m)
		}
	}
	for _, p := range deps(t, "live", true, "./...") {
		if isFletch(p.path) && p.module != self && p.path != root+"/crest/slot" {
			t.Errorf("live depends on %s", p.path)
		}
	}
}

// TestElementsUseOnlyPublicPluginAPI: built-in elements import only
// crest/ast and crest/plugin from Crest, plus images and assets, so a
// third-party plugin can do anything a built-in can. They never import
// crest/tools or other compiler internals. Their tests may use the compiler.
func TestElementsUseOnlyPublicPluginAPI(t *testing.T) {
	allowedPkgs := []string{root + "/crest/ast", root + "/crest/plugin"}
	allowedModules := []string{root, root + "/crest", root + "/images", root + "/assets"}

	external := map[string]bool{}
	for _, dir := range []string{"images", "assets"} {
		for _, p := range deps(t, dir, false, "./...") {
			if !p.std && !isFletch(p.path) {
				external[p.module] = true
			}
		}
	}

	pkgs := deps(t, ".", false, "./elements/...")
	moduleOf := map[string]string{}
	for _, p := range pkgs {
		moduleOf[p.path] = p.module
	}
	for _, p := range pkgs {
		if p.std {
			continue
		}
		switch {
		case isFletch(p.path):
			if !slices.Contains(allowedModules, p.module) {
				t.Errorf("%s pulls in module %q", p.path, p.module)
			}
		case !external[p.module]:
			t.Errorf("%s pulls in %q, which neither images nor assets use", p.path, p.module)
		}
		if !strings.HasPrefix(p.path, root+"/elements/") {
			continue
		}
		for _, imp := range p.imports {
			if !isFletch(imp) || strings.HasPrefix(imp, root+"/elements/") || slices.Contains(allowedPkgs, imp) {
				continue
			}
			if m := moduleOf[imp]; m == root+"/images" || m == root+"/assets" {
				continue
			}
			t.Errorf("%s imports %s; elements may import only %v, images, and assets from Fletch", p.path, imp, allowedPkgs)
		}
	}
}

// TestStandaloneExamplesSkipMetaModule: the standalone examples build with
// no fletch meta-module in their graph.
func TestStandaloneExamplesSkipMetaModule(t *testing.T) {
	for _, name := range []string{"standalone-crest", "standalone-live"} {
		dir := filepath.Join("examples", name)
		if _, err := os.ReadFile(filepath.Join(dir, "go.mod")); err != nil {
			t.Fatalf("%s: standalone example go.mod: %v", dir, err)
		}
		t.Run(name, func(t *testing.T) {
			if slices.Contains(requiredModules(t, dir), root) {
				t.Errorf("%s requires %s", dir, root)
			}
			for _, p := range deps(t, dir, true, "./...") {
				if p.module == root {
					t.Errorf("%s imports %s from the meta-module", dir, p.path)
				}
			}
		})
	}
}
