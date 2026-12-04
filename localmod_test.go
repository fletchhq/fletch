package fletch_test

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The go.mod files require each other at the released version with no
// replace, so the go command in module mode would fetch that version. Run
// it with -modfile=localModFile(dir) to resolve every Fletch module from
// this checkout instead, still in module mode: a replace adds no
// requirement, so a missing one still fails.

// repoModules maps the module path of every go.mod in this repository,
// outside testdata and dot directories, to its absolute directory.
var repoModules = sync.OnceValues(func() (map[string]string, error) {
	top, err := filepath.Abs(".")
	if err != nil {
		return nil, err
	}
	mods := map[string]string{}
	err = filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); p != top && (name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "go.mod" {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(b)) {
			if f := strings.Fields(line); len(f) == 2 && f[0] == "module" && isFletch(f[1]) {
				if other, dup := mods[f[1]]; dup {
					return fmt.Errorf("module %s is in both %s and %s", f[1], other, filepath.Dir(p))
				}
				mods[f[1]] = filepath.Dir(p)
			}
		}
		return nil
	})
	return mods, err
})

// writeLocalModFile writes into tmp a copy of dir's go.mod and go.sum with
// every other Fletch module replaced by its directory, and returns the
// go.mod path.
func writeLocalModFile(dir, tmp string) (string, error) {
	mods, err := repoModules()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	mod, err := os.ReadFile(filepath.Join(abs, "go.mod"))
	if err != nil {
		return "", err
	}
	modFile := filepath.Join(tmp, "go.mod")
	if err := os.WriteFile(modFile, mod, 0o644); err != nil {
		return "", err
	}
	if sum, err := os.ReadFile(filepath.Join(abs, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(tmp, "go.sum"), sum, 0o644); err != nil {
			return "", err
		}
	}
	args := []string{"mod", "edit"}
	for path, d := range mods {
		if d != abs {
			args = append(args, "-replace="+path+"="+d)
		}
	}
	cmd := exec.Command("go", append(args, modFile)...)
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go mod edit: %v\n%s", err, out)
	}
	return modFile, nil
}

// localModFile is writeLocalModFile into a directory the test removes.
func localModFile(t *testing.T, dir string) string {
	t.Helper()
	f, err := writeLocalModFile(dir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return f
}
