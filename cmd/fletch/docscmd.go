package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
	fletchdocs "github.com/fletchhq/fletch/docs"
)

const fletchModule = "github.com/fletchhq/fletch"

// docsDir is the docs directory of the Fletch version the app in the
// working directory uses: the module's directory as the go command
// resolves it (module cache, replace, or the fletch repo itself).
func docsDir(ctx context.Context) (string, bool) {
	out, err := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}", fletchModule).Output()
	if err != nil {
		return "", false
	}
	dir := filepath.Join(strings.TrimSpace(string(out)), "docs")
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", false
	}
	return dir, true
}

// docsFS returns the app's version-matched docs, or the docs built into
// this CLI when the app does not resolve a fletch module.
func docsFS(ctx context.Context) fs.FS {
	if dir, ok := docsDir(ctx); ok {
		return os.DirFS(dir)
	}
	return fletchdocs.FS
}

// docsIndex loads the index `fletch ax sync` wrote, or builds one.
func docsIndex(ctx context.Context) (*ax.DocIndex, error) {
	if b, err := os.ReadFile(filepath.FromSlash(ax.DocsIndexFile)); err == nil {
		if ix, err := ax.LoadDocIndex(b); err == nil {
			return ix, nil
		}
	}
	return ax.BuildDocIndex(docsFS(ctx), fletch.Version)
}

func docsCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	switch args[0] {
	case "path":
		if len(args) != 1 {
			fmt.Fprintln(stderr, usage)
			return 2
		}
		dir, ok := docsDir(ctx)
		if !ok {
			fmt.Fprintln(stderr, "fletch: this directory does not resolve the fletch module; `fletch docs search` uses the docs built into the CLI")
			return 1
		}
		fmt.Fprintln(stdout, dir)
		return 0
	case "search":
		fl := newFlags("docs search", stderr)
		asJSON := fl.Bool("json", false, "print JSON")
		limit := fl.Int("limit", 5, "most results")
		if err := fl.Parse(interspersed(args[1:], "json")); err != nil || fl.NArg() == 0 {
			fmt.Fprintln(stderr, usage)
			return 2
		}
		ix, err := docsIndex(ctx)
		if err != nil {
			fmt.Fprintln(stderr, "fletch:", err)
			return 1
		}
		hits := ix.Search(strings.Join(fl.Args(), " "), *limit)
		if *asJSON {
			if hits == nil {
				hits = []ax.DocHit{}
			}
			return writeValue(stdout, stderr, hits)
		}
		if len(hits) == 0 {
			fmt.Fprintln(stdout, "no matches")
			return 0
		}
		for _, h := range hits {
			fmt.Fprintf(stdout, "%s  %s\n    %s\n", h.ID, h.Title, h.Snippet)
		}
		return 0
	}
	fmt.Fprintln(stderr, usage)
	return 2
}
