package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
)

type copier struct{}

// Copy returns the fallback transformer: it matches everything and writes
// the file unchanged.
func Copy() Transformer { return copier{} }

func (copier) Name() string { return "copy" }

func (copier) Match(string) bool { return true }

func (copier) Transform(_ context.Context, in Input) (Output, error) {
	b, err := fs.ReadFile(in.Src, in.Logical)
	if err != nil {
		return Output{}, err
	}
	return Output{Files: []File{{Path: in.Logical, Data: b}}, Deps: []string{in.Logical}}, nil
}

type esbuild struct{ root string }

// ESBuild returns the JS and TS transformer. Files directly under js/ are
// entry points, bundled, tree-shaken, and in Prod minified, with esbuild's
// Go API; files in subdirectories of js/ are modules that only reach the
// output through an entry point. It reads from root on disk, because the
// bundler resolves imports itself.
func ESBuild(root string) Transformer { return esbuild{root: root} }

func (esbuild) Name() string { return "esbuild" }

func (esbuild) Match(logical string) bool {
	return strings.HasPrefix(logical, "js/") && slices.Contains(jsSourceExts, path.Ext(logical))
}

func (e esbuild) Transform(ctx context.Context, in Input) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if path.Dir(in.Logical) != "js" {
		return Output{}, nil
	}
	absRoot, err := filepath.Abs(e.root)
	if err != nil {
		return Output{}, err
	}
	outdir := filepath.Join(absRoot, "js")
	opts := api.BuildOptions{
		EntryPoints:   []string{filepath.Join(absRoot, filepath.FromSlash(in.Logical))},
		AbsWorkingDir: absRoot,
		Bundle:        true,
		Write:         false,
		Outdir:        outdir,
		EntryNames:    "[name]",
		Format:        api.FormatESModule,
		Platform:      api.PlatformBrowser,
		Target:        api.ES2020,
		TreeShaking:   api.TreeShakingTrue,
		Metafile:      true,
		LogLevel:      api.LogLevelSilent,
	}
	if in.Mode == Prod {
		opts.MinifyWhitespace, opts.MinifyIdentifiers, opts.MinifySyntax = true, true, true
	} else {
		opts.Sourcemap = api.SourceMapInline
	}
	res := api.Build(opts)
	if len(res.Errors) > 0 {
		msgs := api.FormatMessages(res.Errors, api.FormatMessagesOptions{Kind: api.ErrorMessage})
		return Output{}, fmt.Errorf("esbuild: %s", strings.TrimSpace(strings.Join(msgs, "\n")))
	}
	var out Output
	for _, f := range res.OutputFiles {
		rel, err := filepath.Rel(outdir, f.Path)
		if err != nil || strings.HasPrefix(rel, "..") {
			return Output{}, fmt.Errorf("esbuild: output %s outside js/", f.Path)
		}
		out.Files = append(out.Files, File{Path: "js/" + filepath.ToSlash(rel), Data: f.Contents})
	}
	var meta struct {
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	if err := json.Unmarshal([]byte(res.Metafile), &meta); err != nil {
		return Output{}, fmt.Errorf("esbuild metafile: %w", err)
	}
	for in := range meta.Inputs {
		out.Deps = append(out.Deps, filepath.ToSlash(in))
	}
	sort.Strings(out.Deps)
	return out, nil
}
