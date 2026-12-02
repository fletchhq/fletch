package pipeline

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/evanw/esbuild/pkg/api"
)

type cssImports struct{}

// CSSImports returns a Tailwind-free CSS transformer. It inlines relative
// @import chains with esbuild's Go API, reading only from Input.Src, and
// minifies in Prod. url() references are kept as assets-root paths, so the
// build's url() rewriting fingerprints them whichever file they came from.
// Bare and remote imports are not supported, except remote @import URLs,
// which are left as written.
func CSSImports() Transformer { return cssImports{} }

func (cssImports) Name() string { return "css" }

func (cssImports) Match(logical string) bool { return path.Ext(logical) == ".css" }

func (cssImports) Transform(ctx context.Context, in Input) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if in.Src == nil {
		return Output{}, fmt.Errorf("css: no source filesystem for %s", in.Logical)
	}
	var deps []string
	opts := api.BuildOptions{
		EntryPoints: []string{in.Logical},
		Bundle:      true,
		Write:       false,
		Outdir:      "/fletch-out",
		LogLevel:    api.LogLevelSilent,
		Plugins:     []api.Plugin{cssPlugin(in.Src, &deps)},
		Loader:      map[string]api.Loader{".css": api.LoaderCSS},
	}
	if in.Mode == Prod {
		opts.MinifyWhitespace, opts.MinifyIdentifiers, opts.MinifySyntax = true, true, true
	}
	res := api.Build(opts)
	if len(res.Errors) > 0 {
		msgs := api.FormatMessages(res.Errors, api.FormatMessagesOptions{Kind: api.ErrorMessage})
		return Output{}, fmt.Errorf("css: %s", strings.TrimSpace(strings.Join(msgs, "\n")))
	}
	if len(res.OutputFiles) != 1 {
		return Output{}, fmt.Errorf("css: %s produced %d outputs, want 1", in.Logical, len(res.OutputFiles))
	}
	sort.Strings(deps)
	return Output{
		Files: []File{{Path: in.Logical, Data: res.OutputFiles[0].Contents, ContentType: "text/css; charset=utf-8"}},
		Deps:  deps,
	}, nil
}

func cssPlugin(src fs.FS, deps *[]string) api.Plugin {
	var mu sync.Mutex
	edges := map[string][]string{}
	// esbuild accepts CSS import cycles silently; a cycle makes the order of
	// the bundle ambiguous, so it is an error here.
	reaches := func(from, to string) bool {
		seen := map[string]bool{}
		var walk func(n string) bool
		walk = func(n string) bool {
			if n == to {
				return true
			}
			if seen[n] {
				return false
			}
			seen[n] = true
			for _, next := range edges[n] {
				if walk(next) {
					return true
				}
			}
			return false
		}
		return walk(from)
	}
	return api.Plugin{
		Name: "fletch-css",
		Setup: func(b api.PluginBuild) {
			b.OnResolve(api.OnResolveOptions{Filter: ".*"}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if args.Kind == api.ResolveEntryPoint {
					name := path.Clean(args.Path)
					if !fs.ValidPath(name) {
						return api.OnResolveResult{}, fmt.Errorf("invalid entry %q", args.Path)
					}
					return api.OnResolveResult{Path: name, Namespace: srcNamespace}, nil
				}
				if args.Kind == api.ResolveCSSURLToken {
					return resolveCSSURLToken(src, args), nil
				}
				if hasScheme(args.Path) || strings.HasPrefix(args.Path, "//") {
					return api.OnResolveResult{Path: args.Path, External: true}, nil
				}
				target := args.Path
				var want string
				switch {
				case strings.HasPrefix(target, "/"):
					want = path.Clean(strings.TrimPrefix(strings.TrimPrefix(target, "/assets/"), "/"))
				case args.Namespace == srcNamespace:
					want = path.Join(path.Dir(args.Importer), target)
				default:
					return api.OnResolveResult{}, fmt.Errorf("cannot import %q", args.Path)
				}
				if st, err := fs.Stat(src, want); err == nil && st.Mode().IsRegular() && fs.ValidPath(want) {
					if args.Namespace == srcNamespace {
						mu.Lock()
						cycle := reaches(want, args.Importer)
						if !cycle {
							edges[args.Importer] = append(edges[args.Importer], want)
						}
						mu.Unlock()
						if cycle {
							return api.OnResolveResult{}, fmt.Errorf("@import cycle: %s imports %s, which imports %s", args.Importer, want, args.Importer)
						}
					}
					return api.OnResolveResult{Path: want, Namespace: srcNamespace}, nil
				}
				return api.OnResolveResult{}, fmt.Errorf("cannot resolve %q from %s: only relative imports of files inside the assets directory are supported", args.Path, args.Importer)
			})
			b.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: srcNamespace}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
				data, err := fs.ReadFile(src, args.Path)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				mu.Lock()
				*deps = append(*deps, args.Path)
				mu.Unlock()
				contents := string(data)
				return api.OnLoadResult{Contents: &contents, Loader: api.LoaderCSS}, nil
			})
		},
	}
}

// resolveCSSURLToken keeps a url() reference external. A relative reference
// to a file in src is rewritten to the assets-root path, because an
// imported file's directory is not the bundle's directory.
func resolveCSSURLToken(src fs.FS, args api.OnResolveArgs) api.OnResolveResult {
	ref := args.Path
	if hasScheme(ref) || strings.HasPrefix(ref, "//") || strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "#") || ref == "" {
		return api.OnResolveResult{Path: ref, External: true}
	}
	target, suffix := ref, ""
	if i := strings.IndexAny(target, "?#"); i >= 0 {
		target, suffix = target[:i], target[i:]
	}
	if args.Namespace == srcNamespace {
		logical := path.Join(path.Dir(args.Importer), target)
		if fs.ValidPath(logical) {
			if _, err := fs.Stat(src, logical); err == nil {
				return api.OnResolveResult{Path: "/" + logical + suffix, External: true}
			}
		}
	}
	return api.OnResolveResult{Path: ref, External: true}
}

func hasScheme(s string) bool {
	i := strings.Index(s, ":")
	return i > 0 && !strings.ContainsAny(s[:i], "/?#")
}

var (
	tailwindAtRule = regexp.MustCompile(`@(?:tailwind|apply|theme|plugin|source|config|utility|custom-variant|reference)\b`)
	cssNewlines    = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\f", "\n")
	cssImportRef   = regexp.MustCompile(`@import\s+(?:"#(\d+)"|(?i:url)\(\s*(?:"#(\d+)"|([^\s"'()]+))\s*\))`)
)

// cssStrip drops comments from css and replaces each quoted string with
// "#N", where N indexes the string's contents in strs, so at-rules are
// matched only in code. Newlines are normalized first, as CSS does, so a
// backslash before CRLF continues the string.
func cssStrip(css string) (code string, strs []string) {
	css = cssNewlines.Replace(css)
	var b strings.Builder
	for i := 0; i < len(css); i++ {
		c := css[i]
		switch {
		case c == '/' && i+1 < len(css) && css[i+1] == '*':
			end := strings.Index(css[i+2:], "*/")
			if end < 0 {
				return b.String(), strs
			}
			i += end + 3
			b.WriteByte(' ')
		case c == '"' || c == '\'':
			var v strings.Builder
			j := i + 1
			for ; j < len(css) && css[j] != c && css[j] != '\n'; j++ {
				if css[j] == '\\' && j+1 < len(css) {
					j++
				}
				v.WriteByte(css[j])
			}
			i = j
			fmt.Fprintf(&b, `"#%d"`, len(strs))
			strs = append(strs, v.String())
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), strs
}

// usesTailwind reports whether the stylesheet logical, or a stylesheet it
// imports through a relative path, uses a Tailwind directive.
func usesTailwind(src fs.FS, logical string) bool {
	seen := map[string]bool{}
	var walk func(name string) bool
	walk = func(name string) bool {
		if seen[name] {
			return false
		}
		seen[name] = true
		data, err := fs.ReadFile(src, name)
		if err != nil {
			return false
		}
		code, strs := cssStrip(string(data))
		if tailwindAtRule.MatchString(code) {
			return true
		}
		for _, m := range cssImportRef.FindAllStringSubmatch(code, -1) {
			ref := m[3]
			if n := m[1] + m[2]; n != "" {
				i, _ := strconv.Atoi(n)
				ref = strs[i]
			}
			if ref == "tailwindcss" || strings.HasPrefix(ref, "tailwindcss/") {
				return true
			}
			if ref == "" || hasScheme(ref) || strings.HasPrefix(ref, "//") {
				continue
			}
			var next string
			if strings.HasPrefix(ref, "/") {
				next = path.Clean(strings.TrimPrefix(strings.TrimPrefix(ref, "/assets/"), "/"))
			} else {
				next = path.Join(path.Dir(name), ref)
			}
			if walk(next) {
				return true
			}
		}
		return false
	}
	return walk(logical)
}

type cssAuto struct{ tailwind, plain Transformer }

func (cssAuto) Name() string { return "css" }

func (cssAuto) Match(logical string) bool { return path.Ext(logical) == ".css" }

func (c cssAuto) Transform(ctx context.Context, in Input) (Output, error) {
	if in.Src != nil && usesTailwind(in.Src, in.Logical) {
		return c.tailwind.Transform(ctx, in)
	}
	return c.plain.Transform(ctx, in)
}
