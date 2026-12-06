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
// forbidden requirement. Fletch modules resolve from this checkout through
// localModFile.

const root = "fletch.page"

type listedPkg struct {
	path, module string
	std          bool
	imports      []string
}

func goCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", append([]string{args[0], "-modfile=" + localModFile(t, dir)}, args[1:]...)...)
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

// repoDir is this checkout, the working directory the tests start in.
var repoDir, _ = os.Getwd()

// isFletch reports whether path belongs to this repository: fletch.page, or
// a path under it whose first element is a directory here. Every other path
// under fletch.page is an ecosystem module, such as fletch.page/sight.
func isFletch(path string) bool {
	if path == root {
		return true
	}
	rest, ok := strings.CutPrefix(path, root+"/")
	if !ok {
		return false
	}
	first, _, _ := strings.Cut(rest, "/")
	st, err := os.Stat(filepath.Join(repoDir, first))
	return err == nil && st.IsDir()
}

func modulePath(t *testing.T, dir string) string {
	t.Helper()
	return strings.TrimSpace(goCmd(t, dir, "list", "-m"))
}

func requiredModules(t *testing.T, dir string) []string {
	t.Helper()
	return strings.Fields(goCmd(t, dir, "list", "-m", "-f", "{{.Path}}", "all"))
}

// TestStdlibOnlyLeaves: crest (all of crest, crest/ast, crest/plugin,
// crest/slot), router, assets, ax, cli, storage, cache, mail, pubsub, alpine, and live/wasm need
// nothing outside the standard library and import no other Fletch module,
// tests included.
func TestStdlibOnlyLeaves(t *testing.T) {
	for _, dir := range []string{"crest", "router", "assets", "ax", "cli", "storage", "cache", "mail", "pubsub", "live/wasm", "nock", "quiver", "audit", "auth/jwt", "auth/apikey", "auth/rbac", "auth/totp", "auth/passkey", "pdf", "alpine"} {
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

// TestIslandSDKIsTinyGoSafe: the packages an island links (live/wasm,
// without its tests) import none of the packages TinyGo cannot build well,
// and the quickparse island adds only its own shared code.
func TestIslandSDKIsTinyGoSafe(t *testing.T) {
	forbidden := []string{"fmt", "encoding/json", "reflect", "regexp", "net/http", "html/template", "text/template"}
	for _, dir := range []string{"live/wasm", "examples/taskflow/islands/quickparse"} {
		t.Run(dir, func(t *testing.T) {
			cmd := exec.Command("go", "list", "-deps", "-tags", "tinygo", "-f", "{{.ImportPath}}", "./...")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("go list in %s: %v", dir, err)
			}
			for line := range strings.Lines(string(out)) {
				if p := strings.TrimSpace(line); slices.Contains(forbidden, p) {
					t.Errorf("%s links %s", dir, p)
				}
			}
		})
	}
}

// TestNoCrossFletchLeaves: images, auth, quiver, data, config, and httpengine
// import no other Fletch module, tests included. They may use their own
// pure-Go external dependencies (x/crypto, x/image, x/net, x/sys, and so on).
func TestNoCrossFletchLeaves(t *testing.T) {
	for _, dir := range []string{"images", "auth", "quiver", "data", "config", "httpengine"} {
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

// TestAdaptersDependOnlyOnTheirContract: each 1% provider requires, from
// Fletch, only the contract module it implements, tests included. The
// stdlib-only adapters require nothing else at all. images/vips is checked
// with cgo off, its build everywhere.
func TestAdaptersDependOnlyOnTheirContract(t *testing.T) {
	for _, c := range []struct {
		dir        string
		contracts  []string
		stdlibOnly bool
	}{
		{"storage/s3", []string{"storage"}, true},
		{"storage/blob", []string{"storage", "quiver"}, false},
		{"storage/variants", []string{"storage"}, false},
		{"mail/postmark", []string{"mail"}, true},
		{"mail/resend", []string{"mail"}, true},
		{"mail/ses", []string{"mail"}, true},
		{"nock/sqlite", []string{"nock"}, false},
		{"nock/postgres", []string{"nock"}, false},
		{"audit/postgres", []string{"audit"}, false},
		{"auth/oauth", []string{"auth"}, false},
		{"auth/oidc", []string{"auth"}, false},
		{"auth/redis", []string{"auth"}, false},
		{"cache/postgres", []string{"cache"}, false},
		{"cache/redis", []string{"cache"}, false},
		{"config/aws", []string{"config"}, false},
		{"router/ratelimit/postgres", []string{"router"}, false},
		{"router/ratelimit/redis", []string{"router"}, false},
		{"images/prewarm", []string{"images", "quiver"}, false},
		{"images/vips", []string{"images"}, false},
		{"pubsub/nats", []string{"pubsub"}, false},
		{"pubsub/pgnotify", []string{"pubsub", "pubsub/postgres"}, false},
		{"pubsub/postgres", []string{"pubsub"}, false},
		{"pubsub/redis", []string{"pubsub"}, false},
		{"pubsub/sns", []string{"pubsub"}, false},
		{"quiver/postgres", []string{"quiver", "nock"}, false},
		{"quiver/sqs", []string{"quiver"}, false},
		{"quiver/sqlite", []string{"quiver"}, false},
		{"quiver/goqite", []string{"quiver", "quiver/sqlite"}, false},
	} {
		t.Run(c.dir, func(t *testing.T) {
			t.Setenv("CGO_ENABLED", "0")
			self := modulePath(t, c.dir)
			allowed := []string{self}
			for _, m := range c.contracts {
				allowed = append(allowed, root+"/"+m)
			}
			for _, m := range requiredModules(t, c.dir) {
				if (c.stdlibOnly || isFletch(m)) && !slices.Contains(allowed, m) {
					t.Errorf("%s requires %s", self, m)
				}
			}
			for _, p := range deps(t, c.dir, true, "./...") {
				if p.std || slices.Contains(allowed, p.module) {
					continue
				}
				if c.stdlibOnly || isFletch(p.path) {
					t.Errorf("%s depends on %s (module %q)", self, p.path, p.module)
				}
			}
		})
	}
}

// legacyEcosystemModule is the module path prefix of the standalone
// ecosystem repositories (sight, aikit, domains, tally, ...) before they
// moved under fletch.page.
const legacyEcosystemModule = "github.com/fletchhq/"

func isEcosystem(path string) bool {
	return (strings.HasPrefix(path, root+"/") || strings.HasPrefix(path, legacyEcosystemModule)) && !isFletch(path)
}

func isAikit(path string) bool {
	return strings.HasPrefix(path, "github.com/fletchhq/aikit") || path == root+"/aikit" || strings.HasPrefix(path, root+"/aikit/")
}

// TestRootRequiresNoEcosystemModule: the meta-module takes admin panels,
// hosts, and dev dashboard panels through structural interfaces, so it
// requires no ecosystem module except aikit/mcp, which only the fletch CLI
// links (TestRootNeverImportsAI).
func TestRootRequiresNoEcosystemModule(t *testing.T) {
	for _, m := range requiredModules(t, ".") {
		if isEcosystem(m) && m != aikitMCP {
			t.Errorf("%s requires %s", root, m)
		}
	}
}

const aikitMCP = "github.com/fletchhq/aikit/mcp"

// TestRootNeverImportsAI: the dev dashboard's AI panel takes its data
// through DevPanel funcs, so no library package of the meta-module imports
// aikit. Only the fletch CLI (cmd/fletch/runner) imports aikit/mcp, for `fletch
// mcp`; ax and obs stay free of it.
func TestRootNeverImportsAI(t *testing.T) {
	linked := false
	for _, p := range deps(t, ".", true, "./...") {
		if p.module != root {
			continue
		}
		for _, imp := range p.imports {
			if !isAikit(imp) {
				continue
			}
			if p.path == root+"/cmd/fletch/runner" && (imp == aikitMCP || strings.HasPrefix(imp, aikitMCP+"/")) {
				linked = true
				continue
			}
			t.Errorf("%s imports %s; only cmd/fletch/runner may import %s", p.path, imp, aikitMCP)
		}
	}
	if !linked {
		t.Error("cmd/fletch/runner does not import aikit/mcp; drop the requirement from go.mod")
	}
	for _, dir := range []string{"ax", "obs"} {
		for _, m := range requiredModules(t, dir) {
			if isAikit(m) {
				t.Errorf("%s requires %s", dir, m)
			}
		}
	}
}

// TestCrestShotUsesOnlyThePublicPluginAPI: the third-party <CodeShot>
// plugin imports only crest/ast and crest/plugin from Fletch.
func TestCrestShotUsesOnlyThePublicPluginAPI(t *testing.T) {
	dir := filepath.Join("examples", "crestshot")
	allowed := []string{root + "/crest/ast", root + "/crest/plugin"}
	pkgs := deps(t, dir, false, ".")
	self := modulePath(t, dir)
	for _, p := range pkgs {
		if p.path != self {
			continue
		}
		for _, imp := range p.imports {
			if isFletch(imp) && !slices.Contains(allowed, imp) {
				t.Errorf("%s imports %s; a plugin may import only %v from Fletch", self, imp, allowed)
			}
		}
		return
	}
	t.Fatalf("go list did not list %s", self)
}

// TestStandaloneExamplesSkipMetaModule: the standalone examples build with
// no fletch meta-module in their graph.
func TestStandaloneExamplesSkipMetaModule(t *testing.T) {
	for _, name := range []string{"standalone-crest", "standalone-live", "crestshot"} {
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

// TestNoOtelInLeavesOrRoot: OpenTelemetry stays isolated to obs and never
// leaks into crest, router, live, quiver, data, or the root meta-module.
func TestNoOtelInLeavesOrRoot(t *testing.T) {
	for _, dir := range []string{"crest", "router", "live", "quiver", "data", "."} {
		t.Run(dir, func(t *testing.T) {
			for _, m := range requiredModules(t, dir) {
				if strings.HasPrefix(m, "go.opentelemetry.io/") {
					t.Errorf("%s requires OpenTelemetry module %s", dir, m)
				}
			}
			for _, p := range deps(t, dir, true, "./...") {
				if strings.HasPrefix(p.path, "go.opentelemetry.io/") {
					t.Errorf("%s depends on OpenTelemetry package %s", dir, p.path)
				}
			}
		})
	}
}

// TestFletchCommandsShareTheRunner: fletch.page/fletch and
// fletch.page/cmd/fletch are the same command, so each main package imports
// only the shared runner.
func TestFletchCommandsShareTheRunner(t *testing.T) {
	want := []string{root + "/cmd/fletch/runner"}
	for _, c := range []struct{ dir, pkg string }{{"fletch", root + "/fletch"}, {".", root + "/cmd/fletch"}} {
		pattern := "."
		if c.dir == "." {
			pattern = "./cmd/fletch"
		}
		var found bool
		for _, p := range deps(t, c.dir, false, pattern) {
			if p.path != c.pkg {
				continue
			}
			found = true
			if !slices.Equal(p.imports, want) {
				t.Errorf("%s imports %v, want only %v", p.path, p.imports, want)
			}
		}
		if !found {
			t.Errorf("go list did not list %s", c.pkg)
		}
	}
	if m := modulePath(t, "fletch"); m != root+"/fletch" {
		t.Errorf("fletch/go.mod declares %s, want %s/fletch", m, root)
	}
}
