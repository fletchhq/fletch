package runner

import (
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestCoreModuleRootsMatchRepo: coreModuleRoots names exactly the first
// path elements of the modules in this repository.
func TestCoreModuleRootsMatchRepo(t *testing.T) {
	top, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	err = filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p != top && (d.Name() == "testdata" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) {
			return filepath.SkipDir
		}
		if d.IsDir() || d.Name() != "go.mod" {
			return nil
		}
		mod := moduleAt(filepath.Dir(p))
		if rest, ok := strings.CutPrefix(mod, fletchModule+"/"); ok {
			first, _, _ := strings.Cut(rest, "/")
			got[first] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if g, w := slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(coreModuleRoots)); !slices.Equal(g, w) {
		t.Errorf("module roots in the repo = %v, coreModuleRoots = %v", g, w)
	}
}

func TestModulePathKinds(t *testing.T) {
	for _, tc := range []struct {
		path                   string
		fletch, legacy, ecosys bool
	}{
		{"fletch.page", true, false, false},
		{"fletch.page/router", true, false, false},
		{"fletch.page/auth/oidc", true, false, false},
		{"fletch.page/fletch", true, false, false},
		{"fletch.page/sight", false, false, true},
		{"fletch.page/aikit/mcp", false, false, true},
		{"fletch.pagex", false, false, false},
		{"github.com/fletchhq/fletch", false, true, false},
		{"github.com/fletchhq/fletch/live", false, true, false},
		{"github.com/fletchhq/fletchy", false, false, true},
		{"github.com/fletchhq/sight", false, false, true},
		{"example.com/app", false, false, false},
	} {
		if got := isFletchModule(tc.path); got != tc.fletch {
			t.Errorf("isFletchModule(%q) = %v", tc.path, got)
		}
		if got := isLegacyFletchModule(tc.path); got != tc.legacy {
			t.Errorf("isLegacyFletchModule(%q) = %v", tc.path, got)
		}
		if got := isEcosystemModule(tc.path); got != tc.ecosys {
			t.Errorf("isEcosystemModule(%q) = %v", tc.path, got)
		}
	}
}

func TestLegacyFletchError(t *testing.T) {
	for _, tc := range []struct {
		gomod string
		want  bool
	}{
		{"module x\n\nrequire fletch.page v0.5.0\n", false},
		{"module x\n\nrequire github.com/fletchhq/sight v0.3.0\n", false},
		{"module x\n\nrequire github.com/fletchhq/fletch v0.4.0\n", true},
		{"module x\n\nrequire (\n\tfletch.page v0.5.0\n\tgithub.com/fletchhq/fletch/live v0.4.0 // indirect\n)\n", true},
		{"module x\n\nreplace github.com/fletchhq/fletch => ../fletch\n", true},
	} {
		err := legacyFletchError(tc.gomod)
		if (err != nil) != tc.want {
			t.Errorf("legacyFletchError(%q) = %v, want error %v", tc.gomod, err, tc.want)
		}
		if err != nil && !strings.Contains(err.Error(), "moved to fletch.page in v0.5.0") {
			t.Errorf("error does not say where Fletch moved: %v", err)
		}
	}
}

func TestModSyncRefusesLegacyApp(t *testing.T) {
	app := t.TempDir()
	gomod := "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.4.0\n\nreplace github.com/fletchhq/fletch => ../fletch\n"
	if err := os.WriteFile(filepath.Join(app, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := planModSync(app, gomod); err == nil || !strings.Contains(err.Error(), "fletch.page") {
		t.Fatalf("planModSync on a pre-v0.5.0 app: %v", err)
	}
}

// TestParseEcosystemModulesLegacyPaths: an app on a Fletch before v0.5.0
// still gets the docs of its github.com/fletchhq ecosystem modules, and
// Fletch's own modules under the old path are still left out.
func TestParseEcosystemModulesLegacyPaths(t *testing.T) {
	base := t.TempDir()
	writeUnder(t, base, map[string]string{
		"fletch/docs/quickstart.md": "# Quickstart\n",
		"fletch/live/docs/x.md":     "# X\n",
		"pulse/docs/pulse.md":       "# Pulse\n",
	})
	var out []byte
	for _, m := range []listedModule{
		{Path: "github.com/fletchhq/fletch", Version: "v0.4.0", Dir: filepath.Join(base, "fletch")},
		{Path: "github.com/fletchhq/fletch/live", Version: "v0.4.0", Dir: filepath.Join(base, "fletch/live")},
		{Path: "github.com/fletchhq/pulse", Version: "v0.1.0", Dir: filepath.Join(base, "pulse")},
	} {
		b, _ := json.Marshal(m)
		out = append(append(out, b...), '\n')
	}
	var ids []string
	for _, s := range parseEcosystemModules(out) {
		ids = append(ids, s.ID())
	}
	if want := []string{"github.com/fletchhq/pulse@v0.1.0"}; !slices.Equal(ids, want) {
		t.Errorf("sources %v, want %v", ids, want)
	}
}
