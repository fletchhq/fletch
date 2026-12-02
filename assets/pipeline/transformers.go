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
// output through an entry point. Entry points and their relative imports
// are read from Input.Src, never from disk; root only names the output
// directory.
func ESBuild(root string) Transformer { return esbuild{root: root} }

func (esbuild) Name() string { return "esbuild" }

func (esbuild) Match(logical string) bool {
	return strings.HasPrefix(logical, "js/") && slices.Contains(jsSourceExts, path.Ext(logical))
}

const srcNamespace = "fletch-src"

func (e esbuild) Transform(ctx context.Context, in Input) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if path.Dir(in.Logical) != "js" {
		return Output{}, nil
	}
	if in.Src == nil {
		return Output{}, fmt.Errorf("esbuild: no source filesystem for %s", in.Logical)
	}
	absRoot, err := filepath.Abs(e.root)
	if err != nil {
		return Output{}, err
	}
	outdir := filepath.Join(absRoot, "js")
	opts := api.BuildOptions{
		EntryPoints:   []string{in.Logical},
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
		Plugins:       []api.Plugin{srcPlugin(in.Src)},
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
		out.Deps = append(out.Deps, strings.TrimPrefix(in, srcNamespace+":"))
	}
	sort.Strings(out.Deps)
	return out, nil
}

// srcPlugin resolves and loads every module from src in a private
// namespace, so esbuild never reads the host disk. Only the entry point and
// relative imports inside src resolve; bare and absolute imports fail.
func srcPlugin(src fs.FS) api.Plugin {
	return api.Plugin{
		Name: "fletch-src",
		Setup: func(b api.PluginBuild) {
			b.OnResolve(api.OnResolveOptions{Filter: ".*"}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				var want string
				switch {
				case args.Kind == api.ResolveEntryPoint:
					want = path.Clean(args.Path)
				case args.Namespace == srcNamespace && (strings.HasPrefix(args.Path, "./") || strings.HasPrefix(args.Path, "../")):
					want = path.Join(path.Dir(args.Importer), args.Path)
				default:
					return api.OnResolveResult{}, fmt.Errorf("cannot import %q: only relative imports inside the assets directory are supported", args.Path)
				}
				if name, ok := resolveSrc(src, want); ok {
					return api.OnResolveResult{Path: name, Namespace: srcNamespace}, nil
				}
				return api.OnResolveResult{}, fmt.Errorf("cannot resolve %q from %s", args.Path, args.Importer)
			})
			b.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: srcNamespace}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
				data, err := fs.ReadFile(src, args.Path)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				contents := string(data)
				return api.OnLoadResult{Contents: &contents, Loader: api.LoaderDefault}, nil
			})
		},
	}
}

var resolveExts = []string{".tsx", ".ts", ".jsx", ".js", ".mjs", ".css", ".json"}

// resolveSrc finds the file an import names in src, trying it as written,
// with each extension, as a .ts/.tsx twin of a .js/.jsx name, and as a
// directory index.
func resolveSrc(src fs.FS, name string) (string, bool) {
	if !fs.ValidPath(name) || name == "." {
		return "", false
	}
	candidates := []string{name}
	for _, ext := range resolveExts {
		candidates = append(candidates, name+ext)
	}
	switch path.Ext(name) {
	case ".js":
		base := strings.TrimSuffix(name, ".js")
		candidates = append(candidates, base+".ts", base+".tsx")
	case ".jsx":
		candidates = append(candidates, strings.TrimSuffix(name, ".jsx")+".tsx")
	}
	for _, ext := range resolveExts {
		candidates = append(candidates, name+"/index"+ext)
	}
	for _, c := range candidates {
		if st, err := fs.Stat(src, c); err == nil && st.Mode().IsRegular() {
			return c, true
		}
	}
	return "", false
}
