package main

import (
	"bytes"
	"encoding/json"
	goast "go/ast"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

// fakeFletchTree writes a tiny stand-in for a Fletch checkout: the root
// module, three submodules, and modules the sync must skip.
func fakeFletchTree(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "fletch")
	mod := func(rel, name string) {
		upPut(t, root, rel+"/go.mod", "module "+name+"\n\ngo 1.27\n")
	}
	upPut(t, root, "go.mod", "module github.com/fletchhq/fletch\n\ngo 1.27\n")
	upPut(t, root, "fletch.go", "package fletch\n")
	mod("extra", "github.com/fletchhq/fletch/extra")
	upPut(t, root, "extra/extra.go", "package extra\n\nconst Name = \"extra\"\n")
	mod("nock/sqlite", "github.com/fletchhq/fletch/nock/sqlite")
	mod("alpha", "github.com/fletchhq/fletch/alpha")
	mod("examples/demo", "github.com/fletchhq/fletch/examples/demo")
	mod("bench/b", "github.com/fletchhq/fletch/bench/b")
	mod("alpha/testdata/t", "github.com/fletchhq/fletch/alpha/testdata/t")
	mod(".git/x", "github.com/fletchhq/fletch/gitjunk")
	return root
}

const fakeApp = "package main\n\nimport _ \"github.com/fletchhq/fletch/extra\"\n\nfunc main() {}\n"

func fakeAppDir(t *testing.T, replaceRoot string, extraGoMod string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "app")
	gomod := "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.0.0\n"
	if replaceRoot != "" {
		gomod += "\nreplace github.com/fletchhq/fletch => " + replaceRoot + "\n"
	}
	upPut(t, dir, "go.mod", gomod+extraGoMod)
	upPut(t, dir, "main.go", fakeApp)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("GONOSUMDB", "*")
	t.Setenv("GOFLAGS", "")
	return dir
}

func relTo(t *testing.T, from, to string) string {
	t.Helper()
	r, err := filepath.Rel(from, to)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(r)
}

func TestParseGoModReplaces(t *testing.T) {
	src := `module x

replace a.com/one => ../one
replace "a.com/two" v1.0.0 => "./two dir" // note
// replace a.com/commented => ../no
replace (
	a.com/three => /abs/three
	// a.com/skip => ../skip
	a.com/four v1.2.3 => a.com/five v1.0.1
	"a.com/six" => "../six"
)
require a.com/seven v1.0.0
`
	got := parseGoModReplaces(src)
	var names []string
	for _, r := range got {
		names = append(names, r.Old+">"+r.New+"@"+r.NewVersion)
	}
	want := []string{"a.com/one>../one@", "a.com/two>./two dir@", "a.com/three>/abs/three@", "a.com/four>a.com/five@v1.0.1", "a.com/six>../six@"}
	if !slices.Equal(names, want) {
		t.Fatalf("replaces = %q, want %q", names, want)
	}
}

func TestDiscoverFletchSubmodules(t *testing.T) {
	root := fakeFletchTree(t)
	subs, err := discoverFletchSubmodules(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range subs {
		got = append(got, s.Module)
	}
	want := []string{"github.com/fletchhq/fletch/alpha", "github.com/fletchhq/fletch/extra", "github.com/fletchhq/fletch/nock/sqlite"}
	if !slices.Equal(got, want) {
		t.Fatalf("submodules = %q, want %q", got, want)
	}
}

func TestDiagnoseGoBuildError(t *testing.T) {
	generic := "Hint: go.mod / go.sum is out of sync. Run 'go mod tidy' (or 'fletch mod sync')."
	published := fakeAppDir(t, "", "")
	for name, out := range map[string]string{
		"missing go.sum":     "main.go:3:8: missing go.sum entry for module providing package github.com/x/y (imported by example.com/app); to add:\n\tgo get example.com/app",
		"go.mod updates":     "go: updates to go.mod needed; to update it:\n\tgo mod tidy",
		"go.sum updates":     "go: updates to go.sum needed, disabled by -mod=readonly",
		"no required module": "main.go:3:8: no required module provides package github.com/x/y; to add it:\n\tgo get github.com/x/y",
		"cannot find module": "main.go:3:8: cannot find module providing package github.com/x/y",
	} {
		h := diagnoseGoBuildError(published, out)
		if h == nil || h.Text != generic || len(h.Missing) != 0 {
			t.Errorf("%s: hint = %+v", name, h)
		}
	}
	if h := diagnoseGoBuildError(published, "main.go:5:2: undefined: foo"); h != nil {
		t.Errorf("a compile error got a hint: %+v", h)
	}

	tree := fakeFletchTree(t)
	missingOut := "main.go:3:8: no required module provides package github.com/fletchhq/fletch/extra"

	abs := fakeAppDir(t, filepath.ToSlash(tree), "replace github.com/fletchhq/fletch/alpha => "+filepath.ToSlash(tree)+"/alpha\n")
	h := diagnoseGoBuildError(abs, missingOut)
	want := "Hint: your local Fletch checkout (" + filepath.ToSlash(tree) + ") added submodules not yet replaced in go.mod (github.com/fletchhq/fletch/extra, github.com/fletchhq/fletch/nock/sqlite). Run 'fletch mod sync'."
	if h == nil || h.Text != want {
		t.Fatalf("absolute replace hint = %+v\nwant %s", h, want)
	}

	app := fakeAppDir(t, "", "")
	rel := relTo(t, app, tree)
	upPut(t, app, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.0.0\n\nreplace (\n\t\"github.com/fletchhq/fletch\" => "+rel+" // local\n)\n")
	h = diagnoseGoBuildError(app, missingOut)
	if h == nil || !strings.Contains(h.Text, "("+rel+")") || !strings.Contains(h.Text, "alpha, github.com/fletchhq/fletch/extra, github.com/fletchhq/fletch/nock/sqlite") {
		t.Fatalf("relative replace hint = %+v", h)
	}

	upPut(t, app, "go.mod", "module example.com/app\n\ngo 1.27\n\nreplace (\n\tgithub.com/fletchhq/fletch => "+rel+"\n\tgithub.com/fletchhq/fletch/alpha => "+rel+"/alpha\n\tgithub.com/fletchhq/fletch/extra => "+rel+"/extra\n\tgithub.com/fletchhq/fletch/nock/sqlite => "+rel+"/nock/sqlite\n)\n")
	if h := diagnoseGoBuildError(app, missingOut); h == nil || h.Text != generic {
		t.Fatalf("fully replaced hint = %+v", h)
	}
}

func TestModSyncAddsAndUpdatesLocalReplaces(t *testing.T) {
	tree := fakeFletchTree(t)
	app := filepath.Join(filepath.Dir(tree), "app")
	upPut(t, app, "main.go", fakeApp)
	upPut(t, app, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.0.0\n\nreplace github.com/fletchhq/fletch => ../fletch\nreplace github.com/fletchhq/fletch/alpha => ../wrong\n")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")

	res, err := modSync(t.Context(), app, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 2 || len(res.Updated) != 1 || res.Updated[0].Was != "../wrong" || res.Added[0].Target != "../fletch/extra" {
		t.Fatalf("plan = %+v", res)
	}
	before, _ := os.ReadFile(filepath.Join(app, "go.mod"))
	if strings.Contains(string(before), "extra") {
		t.Fatal("dry run wrote go.mod")
	}

	res, err = modSync(t.Context(), app, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Tidy != "ok" {
		t.Fatalf("tidy = %q: %s", res.Tidy, res.TidyError)
	}
	gomod, _ := os.ReadFile(filepath.Join(app, "go.mod"))
	for _, want := range []string{
		"github.com/fletchhq/fletch/extra => ../fletch/extra",
		"github.com/fletchhq/fletch/nock/sqlite => ../fletch/nock/sqlite",
		"github.com/fletchhq/fletch/alpha => ../fletch/alpha",
	} {
		if !strings.Contains(string(gomod), want) {
			t.Errorf("go.mod lacks %q:\n%s", want, gomod)
		}
	}
	if strings.Contains(string(gomod), "examples/demo") || strings.Contains(string(gomod), "../wrong") {
		t.Errorf("go.mod has a skipped or stale replace:\n%s", gomod)
	}

	again, err := modSync(t.Context(), app, false)
	if err != nil || len(again.Added)+len(again.Updated) != 0 || again.Tidy != "ok" {
		t.Fatalf("second run = %+v, %v", again, err)
	}
}

func TestModSyncAbsoluteRoot(t *testing.T) {
	tree := fakeFletchTree(t)
	app := fakeAppDir(t, filepath.ToSlash(tree), "")
	res, err := modSync(t.Context(), app, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 3 || res.Added[1].Target != filepath.ToSlash(tree)+"/extra" || res.Tidy != "ok" {
		t.Fatalf("result = %+v", res)
	}
}

func TestModSyncWithoutLocalReplaceRunsTidy(t *testing.T) {
	app := fakeAppDir(t, "", "")
	upPut(t, app, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire example.com/unused v1.0.0\n")
	upPut(t, app, "main.go", "package main\n\nfunc main() {}\n")
	res, err := modSync(t.Context(), app, false)
	if err != nil || res.Tidy != "ok" || res.LocalRoot != "" || len(res.Added) != 0 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if gomod, _ := os.ReadFile(filepath.Join(app, "go.mod")); strings.Contains(string(gomod), "example.com/unused") {
		t.Fatalf("go mod tidy did not run:\n%s", gomod)
	}
}

func TestModCmd(t *testing.T) {
	tree := fakeFletchTree(t)
	app := fakeAppDir(t, filepath.ToSlash(tree), "")
	out, errOut, code := runCLI(t, "mod", "sync", "--dir", app, "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	var res modSyncResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || !res.DryRun || len(res.Added) != 3 {
		t.Fatalf("json = %s (%v)", out, err)
	}
	out, errOut, code = runCLI(t, "mod", "sync", "--dir", app)
	if code != 0 || !strings.Contains(out, "+ replace github.com/fletchhq/fletch/extra => ") || !strings.Contains(out, "go mod tidy: ok") {
		t.Fatalf("exit %d:\n%s\n%s", code, out, errOut)
	}
	if _, _, code := runCLI(t, "mod"); code != 2 {
		t.Errorf("fletch mod without sync exit %d", code)
	}
	if _, _, code := runCLI(t, "mod", "sync", "extra"); code != 2 {
		t.Errorf("stray argument exit %d", code)
	}
	if _, _, code := runCLI(t, "mod", "sync", "--dir", t.TempDir()); code != 1 {
		t.Errorf("no go.mod exit %d", code)
	}
}

func TestDevTidyFlag(t *testing.T) {
	var out bytes.Buffer
	if code := devCmd(t.Context(), []string{"--tidy", "stray"}, &out, &out); code != 2 {
		t.Fatalf("stray arg exit %d", code)
	}
	if !strings.Contains(usage, "--tidy") || !strings.Contains(usage, "fletch mod sync") {
		t.Error("usage does not list --tidy and fletch mod sync")
	}

	tree := fakeFletchTree(t)
	app := fakeAppDir(t, filepath.ToSlash(tree), "")
	t.Chdir(app)
	var errOut bytes.Buffer
	if err := devTidy(t.Context(), &errOut); err != nil {
		t.Fatalf("devTidy: %v\n%s", err, errOut.String())
	}
	gomod, _ := os.ReadFile("go.mod")
	if !strings.Contains(string(gomod), "fletch/extra =>") || !strings.Contains(errOut.String(), "go mod tidy: ok") {
		t.Fatalf("go.mod:\n%s\nsummary:\n%s", gomod, errOut.String())
	}

	upPut(t, app, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.0.0\n")
	upPut(t, app, "main.go", "package main\n\nimport _ \"example.invalid/nope\"\n\nfunc main() {}\n")
	out.Reset()
	code := devCmd(t.Context(), []string{"--tidy"}, &out, &out)
	if code != 1 || !strings.Contains(out.String(), "fletch dev --tidy:") {
		t.Fatalf("failing tidy exit %d:\n%s", code, out.String())
	}
}

func TestOverlayShowsModuleHint(t *testing.T) {
	hint := "Hint: your local Fletch checkout (../fletch) added submodules not yet replaced in go.mod (github.com/fletchhq/fletch/<x>). Run 'fletch mod sync'."
	fb := &fakeBuild{}
	fb.set([]ax.Diagnostic{{Code: "GO001", Severity: ax.SeverityError,
		Message: "go build failed:\nmain.go:3:8: no required module provides package <x>", Hint: hint}})
	s, ts := newTestDev(t, fb, &fakeAssets{})
	s.rebuild(t.Context())
	code, page := get(t, ts.URL+"/", "text/html")
	if code != http.StatusInternalServerError {
		t.Fatalf("status %d", code)
	}
	for _, want := range []string{"no required module provides package &lt;x&gt;", "Run &#39;fletch mod sync&#39;.", "github.com/fletchhq/fletch/&lt;x&gt;"} {
		if !strings.Contains(page, want) {
			t.Errorf("overlay lacks %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "<x>") {
		t.Error("overlay has unescaped text")
	}
	logs := strings.Join(s.logs.tail(50, ""), "\n")
	if !strings.Contains(logs, hint) || strings.Contains(logs, ":0:0:") {
		t.Errorf("terminal log:\n%s", logs)
	}
}

// TestDevStartupBuildErrorShownOnce: with go.sum missing, the asset
// provider read and the dev build both hit the module error; the error
// text must appear once, with the hint.
func TestDevStartupBuildErrorShownOnce(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": appMain})
	if err := os.Remove("go.sum"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOFLAGS", "-mod=readonly")

	var log bytes.Buffer
	info := appAssets(t.Context(), &log)
	if info.Provider != "" {
		t.Fatalf("assets = %+v", info)
	}
	b := newDevBuilder(&log)
	s := newDevServer(&log, b.build, nil)
	defer s.shutdown()
	s.rebuild(t.Context())

	got := log.String()
	if strings.Contains(got, "cannot read the app's asset provider") || strings.Contains(got, "building the app") {
		t.Errorf("the asset provider read dumped the build error:\n%s", got)
	}
	if n := strings.Count(got, "updates to go.mod needed"); n != 1 {
		t.Errorf("module error shown %d times:\n%s", n, got)
	}
	if !strings.Contains(got, "Hint:") || !strings.Contains(got, "fletch mod sync") {
		t.Errorf("no hint:\n%s", got)
	}
}

func TestUpgradeSyncsLocalReplaces(t *testing.T) {
	upgradeApp(t)
	tree := fakeFletchTree(t)
	t.Setenv("GOWORK", "off")
	upPut(t, ".", "go.mod", "module example.com/demo\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.0.0\n\nreplace github.com/fletchhq/fletch => "+filepath.ToSlash(tree)+"\n")
	before := upGet(t, "go.mod")

	rep := runUpgradeJSON(t, "--dry-run "+fastUpgrade, 0)
	if rep.LocalReplaces == nil || len(rep.LocalReplaces.Added) != 3 || !rep.LocalReplaces.DryRun {
		t.Fatalf("dry run plan = %+v", rep.LocalReplaces)
	}
	if upGet(t, "go.mod") != before {
		t.Fatal("dry run changed go.mod")
	}

	rep = runUpgradeJSON(t, fastUpgrade, 0)
	if rep.LocalReplaces == nil || len(rep.LocalReplaces.Added) != 3 {
		t.Fatalf("plan = %+v", rep.LocalReplaces)
	}
	gomod := upGet(t, "go.mod")
	for _, mod := range []string{"fletch/alpha", "fletch/extra", "fletch/nock/sqlite"} {
		if !strings.Contains(gomod, mod+" => "+filepath.ToSlash(tree)+strings.TrimPrefix(mod, "fletch")) {
			t.Errorf("go.mod lacks a replace for %s:\n%s", mod, gomod)
		}
	}
	rep = runUpgradeJSON(t, fastUpgrade, 0)
	if rep.LocalReplaces == nil || len(rep.LocalReplaces.Added)+len(rep.LocalReplaces.Updated) != 0 {
		t.Fatalf("second run = %+v", rep.LocalReplaces)
	}
}

const missingModOut = "main.go:3:8: no required module provides package github.com/fletchhq/fletch/extra; to add it:\n\tgo get github.com/fletchhq/fletch/extra"

func TestCheckKeepsFullGoDiagnostic(t *testing.T) {
	tree := fakeFletchTree(t)
	app := fakeAppDir(t, filepath.ToSlash(tree), "")
	t.Chdir(app)
	diags, err := goVet(t.Context(), &sourceTree{files: []*goast.File{{}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 || !strings.Contains(diags[0].Message, "to add it:\n\tgo get github.com/fletchhq/fletch/extra") || !strings.Contains(diags[0].Hint, "fletch mod sync") {
		t.Fatalf("diags = %+v", diags)
	}
	if strings.Count(diags[0].Message, "to add it:") != 1 {
		t.Errorf("raw output repeated: %s", diags[0].Message)
	}
}

func TestDevKeepsFullGoDiagnostic(t *testing.T) {
	tree := fakeFletchTree(t)
	app := fakeAppDir(t, filepath.ToSlash(tree), "")
	t.Chdir(app)
	var log bytes.Buffer
	diags, err := newDevBuilder(&log).goBuildDiags(t.Context(), []byte(missingModOut))
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 || !strings.Contains(diags[0].Message, "to add it:\n\tgo get github.com/fletchhq/fletch/extra") || !strings.Contains(diags[0].Hint, "fletch mod sync") {
		t.Fatalf("diags = %+v", diags)
	}
	s := newDevServer(&log, newDevBuilder(&log).build, nil)
	defer s.shutdown()
	s.fail(diags)
	if got := log.String(); strings.Count(got, "go get github.com/fletchhq/fletch/extra") != 1 || !strings.Contains(got, "Hint:") {
		t.Errorf("terminal:\n%s", got)
	}
}

func TestParseGoModReplacesQuotedSlashes(t *testing.T) {
	for _, src := range []string{
		"replace github.com/fletchhq/fletch => \"../fletch//\" // local\n",
		"replace (\n\tgithub.com/fletchhq/fletch => `../fletch//` // local\n)\n",
		"replace \"github.com/fletchhq/fletch\" => \"../fl\\x65tch//\"\n",
	} {
		got := parseGoModReplaces(src)
		if len(got) != 1 || got[0].Old != fletchModule || got[0].New != "../fletch//" {
			t.Errorf("%q parsed as %+v", src, got)
		}
	}
	got := parseGoModReplaces("replace a => ../b // c => ../d\n")
	if len(got) != 1 || got[0].New != "../b" {
		t.Errorf("comment parsed as %+v", got)
	}
}

func TestModSyncSymlinkedCheckout(t *testing.T) {
	tree := fakeFletchTree(t)
	link := filepath.Join(filepath.Dir(tree), "current")
	if err := os.Symlink(tree, link); err != nil {
		t.Skip("no symlinks:", err)
	}
	app := filepath.Join(filepath.Dir(tree), "app")
	upPut(t, app, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.0.0\n\nreplace github.com/fletchhq/fletch => \"../current//\" // local\n")
	res, err := planModSync(app, upGet2(t, app))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 3 || res.Added[0].Target != "../current/alpha" {
		t.Fatalf("plan = %+v", res)
	}
}

func upGet2(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestModSyncKeepsOtherVersionReplaces(t *testing.T) {
	tree := fakeFletchTree(t)
	app := filepath.Join(filepath.Dir(tree), "app")
	upPut(t, app, "main.go", fakeApp)
	upPut(t, app, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire (\n\tgithub.com/fletchhq/fletch v0.0.0\n\tgithub.com/fletchhq/fletch/extra v0.0.0\n)\n\nreplace github.com/fletchhq/fletch => ../fletch\nreplace github.com/fletchhq/fletch/extra v0.0.0 => ../wrong\nreplace github.com/fletchhq/fletch/extra v0.1.0 => example.com/fork v0.1.0\n")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")
	res, err := modSync(t.Context(), app, true)
	if err != nil {
		t.Fatal(err)
	}
	var upd *modReplaceChange
	for i := range res.Updated {
		if strings.HasSuffix(res.Updated[i].Module, "/extra") {
			upd = &res.Updated[i]
		}
	}
	if upd == nil || upd.WasVersion != "v0.0.0" {
		t.Fatalf("plan = %+v", res)
	}
	if err := applyModReplaces(t.Context(), app, res); err != nil {
		t.Fatal(err)
	}
	gomod := upGet2(t, app)
	if !strings.Contains(gomod, "extra v0.1.0 => example.com/fork v0.1.0") || !strings.Contains(gomod, "extra v0.0.0 => ../fletch/extra") || strings.Contains(gomod, "../wrong") {
		t.Errorf("go.mod:\n%s", gomod)
	}
}

func TestCompilerBuildFailureKeepsErrorAndHint(t *testing.T) {
	fletchApp(t, map[string]string{
		"main.go":           appMain,
		"fletch.plugins.go": "//go:build fletchbuild\n\npackage main\n\nimport _ \"example.org/nope\"\n\nfunc main() {}\n",
	})
	t.Setenv("GOFLAGS", "-mod=readonly")
	var log bytes.Buffer
	_, err := ensureCompiler(t.Context(), &log)
	if err == nil {
		t.Fatal("compiler built")
	}
	msg := err.Error()
	if !strings.Contains(msg, "example.org/nope") || !strings.Contains(msg, "Hint:") {
		t.Errorf("error lacks go output or hint: %s", msg)
	}
}

func TestQuotedModuleTextIsNotAModuleError(t *testing.T) {
	app := fakeAppDir(t, "", "")
	for _, out := range []string{
		"main.go:3:15: cannot use \"updates to go.mod needed\" (untyped string constant) as int value in variable declaration",
		"main.go:3:15: cannot use \"missing go.sum entry\" (untyped string constant) as int value",
		"main.go:4:2: undefined: noRequiredModuleProvidesPackage // no required module provides package",
	} {
		if h := diagnoseGoBuildError(app, out); h != nil {
			t.Errorf("%q got hint %+v", out, h)
		}
	}
}

func TestModSyncUnversionedUpdateKeepsVersionedReplaces(t *testing.T) {
	tree := fakeFletchTree(t)
	app := filepath.Join(filepath.Dir(tree), "app")
	upPut(t, app, "main.go", fakeApp)
	upPut(t, app, "go.mod", "module example.com/app\n\ngo 1.27\n\nrequire (\n\tgithub.com/fletchhq/fletch v0.0.0\n\tgithub.com/fletchhq/fletch/extra v0.0.0\n)\n\nreplace (\n\tgithub.com/fletchhq/fletch => ../fletch\n\tgithub.com/fletchhq/fletch/extra => ../wrong-wild\n\tgithub.com/fletchhq/fletch/extra v0.0.0 => ../wrong\n\tgithub.com/fletchhq/fletch/extra v0.1.0 => example.com/fork v0.1.0\n)\n")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")
	res, err := modSync(t.Context(), app, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyModReplaces(t.Context(), app, res); err != nil {
		t.Fatal(err)
	}
	gomod := upGet2(t, app)
	if !strings.Contains(gomod, "extra => ../fletch/extra") ||
		!strings.Contains(gomod, "extra v0.0.0 => ../fletch/extra") ||
		!strings.Contains(gomod, "extra v0.1.0 => example.com/fork v0.1.0") ||
		strings.Contains(gomod, "../wrong") {
		t.Errorf("go.mod:\n%s", gomod)
	}
}
