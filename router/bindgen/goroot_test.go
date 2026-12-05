package bindgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A -trimpath binary has no GOROOT baked in, so with GOROOT unset in the
// environment build.Default.GOROOT is "" and go/build cannot reach the go
// command to find packages in other modules.
func TestGenerateWithoutGOROOT(t *testing.T) {
	saved := baseContext
	t.Cleanup(func() { baseContext = saved })
	baseContext.GOROOT = ""
	t.Setenv("GOROOT", "")

	routerDir, _ := filepath.Abs("..")
	root := t.TempDir()
	for name, src := range map[string]string{
		"mixin/go.mod":   "module example.com/mixin\n\ngo 1.27\n",
		"mixin/mixin.go": "package mixin\n\ntype Fields struct {\n\tName string `form:\"name\" validate:\"required\"`\n}\n",
		"app/go.mod": "module example.com/app\n\ngo 1.27\n\nrequire (\n\tgithub.com/fletchhq/fletch/router v0.0.0\n\texample.com/mixin v0.0.0\n)\n\n" +
			"replace github.com/fletchhq/fletch/router => " + routerDir + "\n\nreplace example.com/mixin => ../mixin\n",
		"app/shop/shop.go": "package shop\n\nimport (\n\t\"example.com/mixin\"\n\t\"github.com/fletchhq/fletch/router\"\n)\n\n" +
			"type Create struct {\n\trouter.Public\n\tmixin.Fields\n\tQ string `query:\"q\"`\n}\n",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Generate(filepath.Join(root, "app", "shop")); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(root, "app", "shop", "shop_bind.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `"name"`) {
		t.Errorf("embedded mixin.Fields not bound:\n%s", src)
	}
}
