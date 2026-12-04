package fletchbuild_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const pluginsGo = `//go:build fletchbuild

package main

import (
	"github.com/fletchhq/fletch/cmd/fletchbuild"
	"github.com/fletchhq/fletch/elements/icon"
)

func main() { fletchbuild.Main(fletchbuild.Elements(icon.Element())) }
`

var localModules = []string{"", "assets", "assets/pipeline", "ax", "crest", "crest/tools", "images", "live", "router"}

// appModule writes a throwaway app that depends on the local Fletch checkout.
func appModule(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	gomod := "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.0.0\n"
	for _, m := range localModules {
		path := strings.TrimSuffix("github.com/fletchhq/fletch/"+m, "/")
		gomod += "\nreplace " + path + " => " + filepath.Join(root, filepath.FromSlash(m)) + "\n"
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":                        gomod,
		"go.sum":                        string(sum),
		"fletch.plugins.go":             pluginsGo,
		"assets/icons/lucide/check.svg": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path d="M20 6 9 17l-5-5"/></svg>`,
		"views/page.go":                 "package views\n\ntype Page struct{}\n",
		"views/page.crest":              "<p><f:icon name=\"lucide:check\" size=\"16\" /> done</p>\n",
	}
	for name, src := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func run(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// TestFletchbuildCompiler builds fletch.plugins.go the way the fletch CLI
// does and drives the resulting compiler.
func TestFletchbuildCompiler(t *testing.T) {
	dir := appModule(t)
	bin := filepath.Join(dir, ".fletch", "bin", "compiler")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	run(t, dir, "go", "build", "-tags", "fletchbuild", "-o", bin, "./fletch.plugins.go")

	out := run(t, dir, bin, "describe", "--json")
	var specs []struct {
		Tag   string `json:"tag"`
		Mode  string `json:"mode"`
		Attrs []struct {
			Name     string `json:"name"`
			Required bool   `json:"required"`
			Default  string `json:"default"`
		} `json:"attrs"`
	}
	if err := json.Unmarshal([]byte(out), &specs); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(specs) != 1 || specs[0].Tag != "f:icon" || specs[0].Mode != "static_or_runtime" || len(specs[0].Attrs) != 4 ||
		!specs[0].Attrs[0].Required || specs[0].Attrs[2].Default != "20" {
		t.Fatalf("describe = %s", out)
	}

	run(t, dir, bin, "compile", "./views")
	code, err := os.ReadFile(filepath.Join(dir, "views", "page_crest.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(code), `width=\"16\" height=\"16\" aria-hidden=\"true\" focusable=\"false\"><path d=\"M20 6 9 17l-5-5\"/></svg> done`) {
		t.Fatalf("icon not inlined:\n%s", code)
	}
	run(t, dir, "go", "vet", "./...")
}
