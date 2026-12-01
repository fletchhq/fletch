package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCheckJSONMapsGoErrors(t *testing.T) {
	crestDir, _ := filepath.Abs("../../..")
	bin := filepath.Join(t.TempDir(), "crest")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"go.mod":            "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch/crest v0.0.0\n\nreplace github.com/fletchhq/fletch/crest => " + crestDir + "\n",
		"views/greet.go":    "package views\n\ntype Greet struct{ Name string }\n",
		"views/greet.crest": "<main>\n  <h1>Hello, {g.Nmae}</h1>\n</main>\n",
	})
	cmd := exec.Command(bin, "check", "--json", "./views")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
		t.Fatalf("exit: %v\n%s", err, out)
	}
	var diags []struct {
		Code, File, Message string
		Line, Col           int
	}
	if err := json.Unmarshal(out, &diags); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(diags) != 1 || diags[0].Code != "GO" || diags[0].File != filepath.Join("views", "greet.crest") || diags[0].Line != 2 || diags[0].Col != 15 {
		t.Fatalf("diags = %+v", diags)
	}
	if _, err := os.Stat(filepath.Join(dir, "views", "greet_crest.go")); !os.IsNotExist(err) {
		t.Fatal("check wrote generated code")
	}
}
