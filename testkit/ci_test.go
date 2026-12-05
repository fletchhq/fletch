package testkit_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCIMatrixCoversEveryModule(t *testing.T) {
	root := ".."
	ci, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Skipf("no CI file: %v", err)
	}
	matrix := map[string]bool{}
	rest := string(ci)
	for {
		_, after, ok := strings.Cut(rest, "        module:\n")
		if !ok {
			break
		}
		for _, line := range strings.Split(after, "\n") {
			item, ok := strings.CutPrefix(line, "          - ")
			if !ok {
				break
			}
			matrix[strings.TrimSpace(item)] = true
		}
		rest = after
	}
	for _, line := range strings.Split(string(ci), "\n") {
		if dir, ok := strings.CutPrefix(strings.TrimSpace(line), "working-directory:"); ok {
			dir = strings.TrimSpace(dir)
			if dir != "" && !strings.Contains(dir, "${{") {
				matrix[dir] = true
			}
		}
	}
	if len(matrix) == 0 {
		t.Fatal("found no modules in the test matrix of ci.yml")
	}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || d.Name() != "go.mod" {
			return nil
		}
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		if !matrix[rel] {
			t.Errorf("module %q is missing from the test matrix of .github/workflows/ci.yml", rel)
		}
		return nil
	}); err != nil {
		t.Fatalf("filepath.WalkDir: %v", err)
	}
}
