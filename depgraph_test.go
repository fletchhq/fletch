package fletch_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The module graph rules of the blueprint (3.1, Phase 0 item 5), checked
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
// crest/slot), router, assets, images, and ax need nothing outside the
// standard library and import no other Fletch module, tests included.
func TestStdlibOnlyLeaves(t *testing.T) {
	for _, dir := range []string{"crest", "router", "assets", "images", "ax"} {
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
// crest/ast and crest/plugin from Crest, so a third-party plugin can do
// anything a built-in can. Their tests may use the compiler.
func TestElementsUseOnlyPublicPluginAPI(t *testing.T) {
	allowed := []string{root + "/crest/ast", root + "/crest/plugin"}
	for _, p := range deps(t, ".", false, "./elements/...") {
		if p.std {
			continue
		}
		if p.module != root && p.module != root+"/crest" {
			t.Errorf("%s pulls in module %q", p.path, p.module)
		}
		if !strings.HasPrefix(p.path, root+"/elements/") {
			continue
		}
		for _, imp := range p.imports {
			if isFletch(imp) && !strings.HasPrefix(imp, root+"/elements/") && !slices.Contains(allowed, imp) {
				t.Errorf("%s imports %s; elements may import only %v from Fletch", p.path, imp, allowed)
			}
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
