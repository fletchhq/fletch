package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestOpenAPIMatchesAISchemaGolden: fletch gen openapi derives the same
// schema from aikit/schema's Golden fixture as package aikit/schema does,
// so validate tags mean the same in OpenAPI and in AI tool and output
// schemas (RFC D10). aikit/schema's TestValidateGolden checks the other
// side. The fixture is read from aikit at the version scaffolds pin.
func TestOpenAPIMatchesAISchemaGolden(t *testing.T) {
	cmd := exec.Command("go", "mod", "download", "-json", aikitModule+"@"+aikitVersion)
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	cmd.Dir = t.TempDir()
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("go mod download %s: %v", aikitModule, err)
	}
	var mod struct{ Dir string }
	if err := json.Unmarshal(raw, &mod); err != nil || mod.Dir == "" {
		t.Fatalf("go mod download %s: %v %s", aikitModule, err, raw)
	}
	dir := filepath.Join(mod.Dir, "schema")
	src, err := os.ReadFile(filepath.Join(dir, "golden_types_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile(filepath.Join(dir, "testdata", "validate.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(src), "package schema_test", `package api

import "github.com/fletchhq/fletch/router"

type GetGolden struct{ router.Public }

func routes(r *router.Router) {
	router.GetJSON(r, "golden", "/golden", func(c *router.Ctx, in *GetGolden) (Golden, error) { return Golden{}, nil })
}`, 1)
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{"go.mod": "module example.com/golden\n\ngo 1.27\n", "api/routes.go": body})
	out, errOut, code := runCLI(t, "gen", "openapi", "--out", "-")
	if code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	got := jget(t, doc, "components", "schemas", "Golden")
	var want any
	if err := json.Unmarshal(golden, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		g, _ := json.MarshalIndent(got, "", "  ")
		t.Errorf("openapi schema of Golden differs from ai/schema's golden:\n%s", g)
	}
}
