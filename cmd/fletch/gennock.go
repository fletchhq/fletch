package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/fletchhq/fletch/nock/diff"
	nockgen "github.com/fletchhq/fletch/nock/gen"
)

// hasNockSchema reports whether root declares tables in modules/*/schema.go
// or database/schema.go.
func hasNockSchema(root string) bool {
	files, _ := filepath.Glob(filepath.Join(root, "modules", "*", "schema.go"))
	if len(files) > 0 {
		return true
	}
	_, err := os.Stat(filepath.Join(root, "database", "schema.go"))
	return err == nil
}

// genNock writes modules/<domain>/schema_gen.go for every module that
// declares tables, and database/schema/schema_gen.go for the shared ones. A
// file that is already current is left alone.
func genNock(root string, stdout io.Writer) error {
	if !hasNockSchema(root) {
		return nil
	}
	s, err := diff.ParseProject(root)
	if err != nil {
		return err
	}
	files, err := nockgen.Generate(s)
	if err != nil {
		return err
	}
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f.Path))
		if old, err := os.ReadFile(p); err == nil && bytes.Equal(old, f.Source) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, f.Source, 0o644); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "wrote", f.Path)
	}
	return nil
}
