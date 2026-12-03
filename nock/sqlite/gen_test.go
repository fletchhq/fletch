package sqlite_test

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/gen"
)

var update = flag.Bool("update", false, "rewrite the generated code of internal/e2e")

const e2eRoot = "internal/e2e"

// TestGeneratedCodeIsCurrent proves that nock gen's output for the e2e
// project is what the e2e tests compile against.
func TestGeneratedCodeIsCurrent(t *testing.T) {
	s, err := diff.ParseProject(e2eRoot)
	if err != nil {
		t.Fatal(err)
	}
	files, err := gen.Generate(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("generated %d files, want 3", len(files))
	}
	for _, f := range files {
		p := filepath.Join(e2eRoot, filepath.FromSlash(f.Path))
		if *update {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, f.Source, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(f.Source) {
			t.Errorf("%s is stale; run go test -run TestGeneratedCodeIsCurrent -update", p)
		}
	}
}
