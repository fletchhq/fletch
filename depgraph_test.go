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

const root = "github.com/fletchhq/fletch"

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
// crest/slot), router, assets, ax, cli, storage, cache, mail, pubsub, alpine, ai, ai/mcp, and live/wasm need
// nothing outside the standard library and import no other Fletch module,
// tests included.
func TestStdlibOnlyLeaves(t *testing.T) {
	for _, dir := range []string{"crest", "router", "assets", "ax", "cli", "storage", "cache", "mail", "pubsub", "live/wasm", "nock", "quiver", "audit", "auth/jwt", "auth/apikey", "auth/rbac", "auth/totp", "auth/passkey", "billing/stripe", "pdf", "alpine", "ai", "ai/mcp"} {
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

// TestDomainsNeedsOnlyXNet: domains requires no other Fletch module, and
// outside the standard library links only golang.org/x/net (idna and
// publicsuffix; its tests also use dns/dnsmessage) and the golang.org/x/text
// packages idna needs. The module graph of x/net itself is not checked.
func TestDomainsNeedsOnlyXNet(t *testing.T) {
	t.Setenv("CGO_ENABLED", "0")
	self := modulePath(t, "domains")
	allowed := []string{self, "golang.org/x/net", "golang.org/x/text"}
	for _, m := range requiredModules(t, "domains") {
		if isFletch(m) && m != self {
			t.Errorf("%s requires %s", self, m)
		}
	}
	for _, p := range deps(t, "domains", true, "./...") {
		if !p.std && !slices.Contains(allowed, p.module) {
			t.Errorf("%s depends on %s (module %q)", self, p.path, p.module)
		}
	}
	for _, p := range deps(t, "domains", false, "./...") {
		if p.module == "golang.org/x/net" && !slices.Contains([]string{"golang.org/x/net/idna", "golang.org/x/net/publicsuffix"}, p.path) {
			t.Errorf("%s links %s; only idna and publicsuffix are allowed outside tests", self, p.path)
		}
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
		{"ai/openai", []string{"ai"}, true},
		{"ai/anthropic", []string{"ai"}, true},
		{"ai/gemini", []string{"ai"}, true},
		{"ai/bedrock", []string{"ai"}, false},
		{"ai/vertex", []string{"ai", "ai/gemini"}, false},
		// ai/agent's leaves come with it; TestAIRuntimeDependsOnlyOnLeaves
		// holds ai/nock's own imports to ai, ai/agent, and nock.
		{"ai/nock", []string{"ai", "ai/agent", "nock", "quiver", "pubsub", "router", "audit", "cli"}, false},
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

// TestAdminDependsOnlyOnLeaves: admin requires, from Fletch, only the leaf
// modules its views, auth, data, jobs, events, and file layers use, tests
// included. It never requires the root meta-module or an adapter.
func TestAdminDependsOnlyOnLeaves(t *testing.T) {
	t.Setenv("CGO_ENABLED", "0")
	self := modulePath(t, "admin")
	allowed := []string{self}
	for _, m := range []string{"alpine", "audit", "auth", "auth/rbac", "crest", "images", "live", "nock", "pubsub", "quiver", "router", "storage"} {
		allowed = append(allowed, root+"/"+m)
	}
	for _, m := range requiredModules(t, "admin") {
		if isFletch(m) && !slices.Contains(allowed, m) {
			t.Errorf("%s requires %s", self, m)
		}
	}
	for _, p := range deps(t, "admin", true, "./...") {
		if isFletch(p.path) && !slices.Contains(allowed, p.module) {
			t.Errorf("%s depends on %s (module %q)", self, p.path, p.module)
		}
	}
}

// TestAIRuntimeDependsOnlyOnLeaves: ai/agent requires, from Fletch, only
// the stdlib-only leaves it builds on, tests included. The packages of
// ai/live, ai/nock, and ai/converse import only their contract from Fletch; their module
// graphs, tests included, add nothing beyond the contract and ai/agent's
// leaves.
func TestAIRuntimeDependsOnlyOnLeaves(t *testing.T) {
	agentLeaves := []string{"ai", "quiver", "pubsub", "router", "audit", "cli"}
	for _, c := range []struct {
		dir      string
		contract []string
	}{
		{"ai/agent", agentLeaves},
		{"ai/live", []string{"ai", "ai/agent", "live", "crest"}},
		{"ai/nock", []string{"ai", "ai/agent", "nock"}},
		{"ai/converse", []string{"ai", "ai/agent", "quiver", "router"}},
	} {
		t.Run(c.dir, func(t *testing.T) {
			t.Setenv("CGO_ENABLED", "0")
			self := modulePath(t, c.dir)
			direct := []string{self}
			for _, m := range c.contract {
				direct = append(direct, root+"/"+m)
			}
			graph := slices.Clone(direct)
			for _, m := range agentLeaves {
				graph = append(graph, root+"/"+m)
			}
			for _, m := range requiredModules(t, c.dir) {
				if isFletch(m) && !slices.Contains(graph, m) {
					t.Errorf("%s requires %s", self, m)
				}
			}
			for _, p := range deps(t, c.dir, true, "./...") {
				if isFletch(p.path) && !slices.Contains(graph, p.module) {
					t.Errorf("%s depends on %s (module %q)", self, p.path, p.module)
				}
			}
			pkgs := deps(t, c.dir, false, "./...")
			moduleOf := map[string]string{}
			for _, p := range pkgs {
				moduleOf[p.path] = p.module
			}
			for _, p := range pkgs {
				if p.module != self {
					continue
				}
				for _, imp := range p.imports {
					if isFletch(imp) && !slices.Contains(direct, moduleOf[imp]) {
						t.Errorf("%s imports %s (module %q)", p.path, imp, moduleOf[imp])
					}
				}
			}
		})
	}
}

// TestRootDoesNotRequireAdmin: fletch.MountAdmin takes panels through a
// structural interface, so the meta-module never pulls admin in.
func TestRootDoesNotRequireAdmin(t *testing.T) {
	if slices.Contains(requiredModules(t, "."), root+"/admin") {
		t.Errorf("%s requires %s/admin", root, root)
	}
	for _, p := range deps(t, ".", true, ".") {
		if p.module == root+"/admin" {
			t.Errorf("%s imports %s", root, p.path)
		}
	}
}

// TestRootDoesNotRequireAI: the dev dashboard's AI panel takes its data
// through DevPanel funcs, so no package an app binary links pulls in ai or
// its drivers. The meta-module may require ai/mcp, and only because the
// fletch CLI (cmd/fletch) serves `fletch mcp` with it; ax stays pure data.
func TestRootDoesNotRequireAI(t *testing.T) {
	for _, m := range requiredModules(t, ".") {
		if (m == root+"/ai" || strings.HasPrefix(m, root+"/ai/")) && m != root+"/ai/mcp" {
			t.Errorf("%s requires %s", root, m)
		}
	}
	for _, p := range deps(t, ".", true, ".") {
		if p.path == root+"/ai" || strings.HasPrefix(p.path, root+"/ai/") {
			t.Errorf("%s imports %s", root, p.path)
		}
	}
}

// TestCLIImportsOnlyMCPFromAI: of the AI umbrella, the fletch CLI links
// ai/mcp and nothing else.
func TestCLIImportsOnlyMCPFromAI(t *testing.T) {
	linked := false
	for _, p := range deps(t, ".", false, "./cmd/fletch") {
		switch {
		case p.module == root+"/ai/mcp":
			linked = true
		case p.path == root+"/ai" || strings.HasPrefix(p.path, root+"/ai/"):
			t.Errorf("cmd/fletch imports %s", p.path)
		}
	}
	if !linked {
		t.Error("cmd/fletch does not import ai/mcp; drop the requirement from go.mod")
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
	for _, name := range []string{"standalone-crest", "standalone-live", "standalone-ai", "crestshot"} {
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
// leaks into crest, router, live, quiver, data, ai, ai/mcp, ai/agent, ai/converse, or the root meta-module.
func TestNoOtelInLeavesOrRoot(t *testing.T) {
	for _, dir := range []string{"crest", "router", "live", "quiver", "data", "ai", "ai/mcp", "ai/agent", "ai/converse", "."} {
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
