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
	"github.com/fletchhq/fletch/cli"
	fletchdocs "github.com/fletchhq/fletch/docs"
	fletchskills "github.com/fletchhq/fletch/skills"
)

const fletchModule = "github.com/fletchhq/fletch"

// fletchModuleSubdir returns the directory name inside the Fletch module
// the app in the working directory uses, as the go command resolves it
// (module cache, replace, or the fletch repo itself).
func fletchModuleSubdir(ctx context.Context, name string) (string, bool) {
	out, err := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}", fletchModule).Output()
	if err != nil {
		return "", false
	}
	dir := filepath.Join(strings.TrimSpace(string(out)), name)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", false
	}
	return dir, true
}

// docsDir is the docs directory of the app's Fletch version.
func docsDir(ctx context.Context) (string, bool) { return fletchModuleSubdir(ctx, "docs") }

// docsFS returns the app's version-matched docs, or the docs built into
// this CLI when the app does not resolve a fletch module.
func docsFS(ctx context.Context) fs.FS {
	if dir, ok := docsDir(ctx); ok {
		return os.DirFS(dir)
	}
	return fletchdocs.FS
}

// skillsFS returns the app's version-matched skills tree, or the one built
// into this CLI when the app does not resolve a fletch module that has one.
func skillsFS(ctx context.Context) fs.FS {
	if dir, ok := fletchModuleSubdir(ctx, "skills"); ok {
		return os.DirFS(dir)
	}
	return fletchskills.FS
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

type docTopic struct {
	Topic string `json:"topic"`
	Title string `json:"title"`
	Path  string `json:"path"`
}

// docTopics lists the .md files at the root of fsys, by topic name.
func docTopics(fsys fs.FS) ([]docTopic, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var out []docTopic
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".md") {
			continue
		}
		t := docTopic{Topic: strings.TrimSuffix(name, ".md"), Path: name}
		if b, err := fs.ReadFile(fsys, name); err == nil {
			for line := range strings.Lines(string(b)) {
				if rest, ok := strings.CutPrefix(line, "# "); ok {
					t.Title = strings.TrimSpace(rest)
					break
				}
			}
		}
		out = append(out, t)
	}
	return out, nil
}

func docsList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("docs list", stderr)
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() != 0 {
		fmt.Fprintln(stderr, commandUsage("docs"))
		return 2
	}
	topics, err := docTopics(docsFS(ctx))
	if err != nil {
		fmt.Fprintln(stderr, "fletch:", err)
		return 1
	}
	if *asJSON {
		if topics == nil {
			topics = []docTopic{}
		}
		return writeValue(stdout, stderr, topics)
	}
	st := cli.StyleFor(stdout)
	rows := make([][]string, 0, len(topics))
	for _, t := range topics {
		rows = append(rows, []string{st.Cyan(t.Topic), t.Title})
	}
	cli.Table(stdout, st, "  ", nil, rows)
	fmt.Fprintf(stdout, "\n%s\n", st.Dim("fletch docs show <topic> prints one; fletch docs search <query> searches them all"))
	return 0
}

func docsShow(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("docs show", stderr)
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() != 1 {
		fmt.Fprintln(stderr, commandUsage("docs"))
		return 2
	}
	fsys := docsFS(ctx)
	topic := strings.TrimSuffix(filepath.ToSlash(fl.Arg(0)), ".md")
	b, err := fs.ReadFile(fsys, topic+".md")
	if err != nil || strings.Contains(topic, "/") {
		fmt.Fprintf(stderr, "fletch docs: unknown topic %q\nrun 'fletch docs list' to see the topics\n", fl.Arg(0))
		return 1
	}
	if *asJSON {
		return writeValue(stdout, stderr, map[string]string{"topic": topic, "text": string(b)})
	}
	stdout.Write(b)
	if len(b) > 0 && b[len(b)-1] != '\n' {
		fmt.Fprintln(stdout)
	}
	return 0
}

func docsCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return docsList(ctx, args, stdout, stderr)
	}
	switch args[0] {
	case "list":
		return docsList(ctx, args[1:], stdout, stderr)
	case "show":
		return docsShow(ctx, args[1:], stdout, stderr)
	case "path":
		if len(args) != 1 {
			fmt.Fprintln(stderr, commandUsage("docs"))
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
			fmt.Fprintln(stderr, commandUsage("docs"))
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
	fmt.Fprintln(stderr, commandUsage("docs"))
	return 2
}
