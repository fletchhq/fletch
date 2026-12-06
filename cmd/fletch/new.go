package main

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
	fletchdocs "github.com/fletchhq/fletch/docs"
	fletchskills "github.com/fletchhq/fletch/skills"
)

const newUsage = `usage:
  fletch new <name|path> [--dir <path>] [--module <go module path>] [--fletch-path <fletch checkout>] [--single-config] [--js esbuild|importmap|vite] [--pm npm|pnpm|bun] [--template web|agent] [--site]`

var appNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// newCmd writes a runnable app: `fletch new <name>`.
func newCmd(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("new", stderr)
	dir := fl.String("dir", "", "directory to create (default ./<name>)")
	module := fl.String("module", "", "Go module path (default <name>)")
	fletchPath := fl.String("fletch-path", "", "a local Fletch checkout: replace every Fletch module with it")
	single := fl.Bool("single-config", false, "write one config/app.yaml with every section instead of one file per section")
	js := fl.String("js", "esbuild", "front end: esbuild (bundled by Fletch, no Node), importmap (unbundled ES modules, no Node), or vite (a Vite project in web/, needs Node or Bun)")
	pm := fl.String("pm", "", "with --js vite: the package manager that runs Vite, npm, pnpm, or bun (default npm)")
	template := fl.String("template", "web", "web, or agent: the web app plus an AI assistant module with web chat, tools, approvals, chat platforms, and evals")
	site := fl.Bool("site", false, "a static marketing or docs site: Markdown content, Crest pages, and export and preview commands, with no database")
	if err := fl.Parse(interspersed(args, "single-config", "site")); err != nil || fl.NArg() != 1 {
		fmt.Fprintln(stderr, newUsage)
		return 2
	}
	v := scaffoldVariant{single: *single, js: *js, pm: *pm, template: *template}
	if !slices.Contains(templates, v.template) {
		fmt.Fprintf(stderr, "fletch new: --template %q: use one of %s\n", v.template, strings.Join(templates, ", "))
		return 2
	}
	if *site {
		switch {
		case v.template != "web":
			fmt.Fprintln(stderr, "fletch new: --site cannot be combined with --template")
			return 2
		case v.single, v.js != "esbuild", v.pm != "":
			fmt.Fprintln(stderr, "fletch new: --site cannot be combined with --single-config, --js, or --pm")
			return 2
		}
		v.template = siteTemplate
	}
	if !slices.Contains(jsModes, v.js) {
		fmt.Fprintf(stderr, "fletch new: --js %q: use one of %s\n", v.js, strings.Join(jsModes, ", "))
		return 2
	}
	switch {
	case v.pm != "" && v.js != "vite":
		fmt.Fprintln(stderr, "fletch new: --pm applies only to --js vite")
		return 2
	case v.js == "vite" && v.pm == "":
		v.pm = "npm"
	case v.pm != "" && !slices.Contains(packageManagers, v.pm):
		fmt.Fprintf(stderr, "fletch new: --pm %q: use one of %s\n", v.pm, strings.Join(packageManagers, ", "))
		return 2
	}
	name := fl.Arg(0)
	if strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		path := name
		name = filepath.Base(filepath.Clean(path))
		if !appNameRE.MatchString(name) {
			fmt.Fprintf(stderr, "fletch new: %q is not an app name (from the last element of %q): use lower-case letters, digits, '-' and '_', starting with a letter\nhint: name the app and give the directory, as in fletch new myapp --dir %s\n", name, path, path)
			return 2
		}
		if *dir == "" {
			*dir = path
		}
	}
	if !appNameRE.MatchString(name) {
		fmt.Fprintf(stderr, "fletch new: %q is not an app name: use lower-case letters, digits, '-' and '_', starting with a letter\n", name)
		return 2
	}
	if *dir == "" {
		*dir = name
	}
	if *module == "" {
		*module = name
	}
	if strings.ContainsAny(*module, " \t\n\"`\\") {
		fmt.Fprintf(stderr, "fletch new: %q is not a Go module path\n", *module)
		return 2
	}
	if entries, err := os.ReadDir(*dir); err == nil && len(entries) > 0 {
		fmt.Fprintf(stderr, "fletch new: %s exists and is not empty\n", *dir)
		return 1
	}
	files, err := scaffoldFilesWith(name, *module, *fletchPath, v)
	if err != nil {
		fmt.Fprintln(stderr, "fletch new:", err)
		return 1
	}
	for _, f := range files {
		p := filepath.Join(*dir, filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			fmt.Fprintln(stderr, "fletch new:", err)
			return 1
		}
		if err := os.WriteFile(p, []byte(f.content), 0o644); err != nil {
			fmt.Fprintln(stderr, "fletch new:", err)
			return 1
		}
	}
	if err := writeScaffoldManifest(*dir, newScaffoldManifestWith(name, *module, *fletchPath, v)); err != nil {
		fmt.Fprintln(stderr, "fletch new:", err)
		return 1
	}
	count := len(files)
	in := ax.SyncInput{Version: fletch.Version, Docs: fletchdocs.FS, Skills: fletchskills.FS, Module: *module}
	if res, err := ax.Sync(*dir, in); err != nil {
		fmt.Fprintln(stderr, "fletch new: writing the agent files failed (run fletch ax sync in the app):", err)
	} else {
		count += len(res.Wrote)
	}
	fmt.Fprintf(stdout, "created %s (%d files)\n", filepath.ToSlash(*dir), count)
	if v.js == "vite" {
		fmt.Fprintf(stdout, "front end: cd %s && %s install\n", filepath.ToSlash(filepath.Join(*dir, "web")), v.pm)
	}
	if v.template == siteTemplate {
		fmt.Fprintf(stdout, "next: cd %s && go mod tidy && fletch dev   (fletch export writes dist/, fletch preview serves it)\n", filepath.ToSlash(*dir))
	} else if v.template == "agent" {
		fmt.Fprintf(stdout, "next: cd %s && go mod tidy && fletch ax sync && fletch dev   (ax sync adds aikit's agent skills)\n", filepath.ToSlash(*dir))
	} else if *fletchPath == "" {
		fmt.Fprintf(stdout, "next: cd %s && go mod tidy && fletch dev\n", filepath.ToSlash(*dir))
	} else {
		fmt.Fprintf(stdout, "next: cd %s && fletch dev   (go test ./... runs the tests)\n", filepath.ToSlash(*dir))
	}
	return 0
}

type scaffoldFile struct{ path, content string }

func scaffoldFiles(name, module, fletchPath string) ([]scaffoldFile, error) {
	return scaffoldFilesFor(name, module, fletchPath, false)
}

// scaffoldFilesFor is scaffoldFiles with the one-file config layout when
// single is set.
func scaffoldFilesFor(name, module, fletchPath string, single bool) ([]scaffoldFile, error) {
	return scaffoldFilesWith(name, module, fletchPath, scaffoldVariant{single: single})
}

// scaffoldFilesWith is scaffoldFiles for the variant v.
func scaffoldFilesWith(name, module, fletchPath string, v scaffoldVariant) ([]scaffoldFile, error) {
	gomod, gosum, err := scaffoldGoModWith(module, fletchPath, v)
	if err != nil {
		return nil, err
	}
	r := scaffoldReplacer(name, module, v)
	files := []scaffoldFile{{"go.mod", gomod}}
	if gosum != "" {
		files = append(files, scaffoldFile{"go.sum", gosum})
	}
	for _, t := range scaffoldTemplatesWith(v) {
		files = append(files, scaffoldFile{strings.ReplaceAll(t.path, "{{name}}", name), r.Replace(t.content)})
	}
	return files, nil
}

// scaffoldGoMod writes go.mod. With a local checkout every Fletch module is
// replaced by it, because replace in a dependency's go.mod is ignored, and
// the checkout's requirements and go.sum are copied so the app builds with
// no network.
func scaffoldGoMod(module, fletchPath string) (gomod, gosum string, err error) {
	return scaffoldGoModWith(module, fletchPath, scaffoldVariant{})
}

// scaffoldGoModWith is scaffoldGoMod for the variant v, which may import
// more Fletch modules.
func scaffoldGoModWith(module, fletchPath string, v scaffoldVariant) (gomod, gosum string, err error) {
	mods := scaffoldModules
	switch v.template {
	case "agent":
		mods = slices.Concat(scaffoldModules, scaffoldAgentModules)
	case siteTemplate:
		mods = scaffoldSiteModules
	}
	var b strings.Builder
	fmt.Fprintf(&b, "module %s\n\ngo %s\n", module, scaffoldGoVersion)
	if fletchPath == "" {
		fmt.Fprint(&b, "\nrequire (\n")
		for _, m := range mods {
			fmt.Fprintf(&b, "\t%s %s\n", m, requireVersion(m))
		}
		fmt.Fprint(&b, ")\n")
		return b.String(), "", nil
	}
	root, err := filepath.Abs(fletchPath)
	if err != nil {
		return "", "", err
	}
	rootMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", "", fmt.Errorf("--fletch-path %s is not a Fletch checkout: %w", fletchPath, err)
	}
	if moduleAt(root) != "github.com/fletchhq/fletch" {
		return "", "", fmt.Errorf("--fletch-path %s holds module %q, not github.com/fletchhq/fletch", fletchPath, moduleAt(root))
	}
	requires, replaces := goModDirectives(string(rootMod))
	// testkit is a module of its own, so its requirements and replacements
	// join the app's.
	if tkMod, err := os.ReadFile(filepath.Join(root, "testkit", "go.mod")); err == nil {
		tkReq, tkRep := goModDirectives(string(tkMod))
		requires = append(requires, tkReq...)
		for _, r := range tkRep {
			f := strings.Fields(r)
			if len(f) == 3 && f[1] == "=>" && (strings.HasPrefix(f[2], "./") || strings.HasPrefix(f[2], "../")) {
				r = f[0] + " => " + filepath.ToSlash(filepath.Join(root, "testkit", filepath.FromSlash(f[2])))
			}
			replaces = append(replaces, r)
		}
	}
	var agentSum []byte
	if v.template == "agent" {
		var dirs []string
		for _, m := range scaffoldAgentModules {
			if rest, ok := strings.CutPrefix(m, fletchModule+"/"); ok {
				dirs = append(dirs, rest)
			}
		}
		requires, agentSum = mergeModFiles(root, dirs, requires, nil)
	}
	have := map[string]bool{}
	requires = slices.DeleteFunc(requires, func(r string) bool {
		name := strings.Fields(r)[0]
		dup := have[name]
		have[name] = true
		return dup
	})
	for _, m := range mods {
		if !have[m] {
			requires = append(requires, m+" "+requireVersion(m))
		}
	}
	fmt.Fprint(&b, "\nrequire (\n")
	for _, r := range requires {
		fmt.Fprintf(&b, "\t%s\n", r)
	}
	fmt.Fprint(&b, ")\n\nreplace (\n")
	fmt.Fprintf(&b, "\tgithub.com/fletchhq/fletch => %s\n", filepath.ToSlash(root))
	seen := map[string]bool{"github.com/fletchhq/fletch": true}
	for _, r := range replaces {
		f := strings.Fields(r)
		if len(f) != 3 || f[1] != "=>" || seen[f[0]] {
			continue
		}
		target := f[2]
		if strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") {
			target = filepath.ToSlash(filepath.Join(root, filepath.FromSlash(target)))
		}
		seen[f[0]] = true
		fmt.Fprintf(&b, "\t%s => %s\n", f[0], target)
	}
	subs, err := discoverFletchSubmodules(root)
	if err != nil {
		return "", "", err
	}
	realRoot := root
	if r, err := filepath.EvalSymlinks(root); err == nil {
		realRoot = r
	}
	for _, s := range subs {
		rel, err := filepath.Rel(realRoot, s.Dir)
		if err != nil || seen[s.Module] {
			continue
		}
		seen[s.Module] = true
		fmt.Fprintf(&b, "\t%s => %s\n", s.Module, filepath.ToSlash(filepath.Join(root, rel)))
	}
	fmt.Fprint(&b, ")\n")
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", "", err
	}
	if tkSum, err := os.ReadFile(filepath.Join(root, "testkit", "go.sum")); err == nil {
		have := map[string]bool{}
		for l := range strings.Lines(string(sum)) {
			have[l] = true
		}
		for l := range strings.Lines(string(tkSum)) {
			if !have[l] {
				sum = append(sum, l...)
			}
		}
	}
	sumLines := map[string]bool{}
	for l := range strings.Lines(string(sum)) {
		sumLines[l] = true
	}
	for l := range strings.Lines(string(agentSum)) {
		if !sumLines[l] {
			sum = append(sum, l...)
		}
	}
	return b.String(), string(sum), nil
}

// goModDirectives lists the require and replace lines of a go.mod, without
// the keyword.
func goModDirectives(mod string) (requires, replaces []string) {
	section := ""
	for line := range strings.Lines(mod) {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "module ") || strings.HasPrefix(line, "go "):
		case line == ")":
			section = ""
		case line == "require (":
			section = "require"
		case line == "replace (":
			section = "replace"
		case strings.HasPrefix(line, "require "):
			requires = append(requires, strings.TrimPrefix(line, "require "))
		case strings.HasPrefix(line, "replace "):
			replaces = append(replaces, strings.TrimPrefix(line, "replace "))
		case section == "require":
			requires = append(requires, line)
		case section == "replace":
			replaces = append(replaces, line)
		}
	}
	return requires, replaces
}

const scaffoldGoVersion = "1.27"

// scaffoldModules are the Fletch modules the scaffold imports, required at
// this release when no checkout is given.
var scaffoldModules = []string{
	"github.com/fletchhq/fletch",
	"github.com/fletchhq/fletch/assets",
	"github.com/fletchhq/fletch/cli",
	"github.com/fletchhq/fletch/config",
	"github.com/fletchhq/fletch/crest",
	"github.com/fletchhq/fletch/nock",
	"github.com/fletchhq/fletch/nock/postgres",
	"github.com/fletchhq/fletch/nock/sqlite",
	"github.com/fletchhq/fletch/router",
	"github.com/fletchhq/fletch/storage",
	"github.com/fletchhq/fletch/testkit",
}

//go:embed all:scaffold
var scaffoldFS embed.FS

// scaffoldTemplates are the files fletch new writes: every file under
// scaffold/, minus its .tmpl suffix, with {{name}} and {{module}} filled in
// when written.
var scaffoldTemplates = loadScaffoldTemplates()

//go:embed singleconfig/app.yaml.tmpl
var singleConfigYAML string

// splitConfigFiles are the per-section files that the single-config layout
// folds into config/app.yaml.
var splitConfigFiles = []string{"config/database.yaml", "config/mail.yaml", "config/storage.yaml"}

// scaffoldTemplatesFor is scaffoldTemplates, or with single set the
// one-file config layout.
func scaffoldTemplatesFor(single bool) []scaffoldFile {
	if !single {
		return scaffoldTemplates
	}
	out := make([]scaffoldFile, 0, len(scaffoldTemplates))
	for _, t := range scaffoldTemplates {
		switch {
		case slices.Contains(splitConfigFiles, t.path):
		case t.path == "config/app.yaml":
			out = append(out, scaffoldFile{t.path, singleConfigYAML})
		default:
			out = append(out, t)
		}
	}
	return out
}

// scaffoldVariant is what the fletch new flags change about the files:
// the config layout, the front end, and Vite's package manager.
type scaffoldVariant struct {
	single bool
	// js is "esbuild" (or ""), "importmap", or "vite".
	js string
	// pm is "npm", "pnpm", or "bun" with js "vite", else "".
	pm string
	// template is "web" (or ""), "agent", or "site".
	template string
}

var (
	jsModes         = []string{"esbuild", "importmap", "vite"}
	packageManagers = []string{"npm", "pnpm", "bun"}
)

//go:embed all:scaffoldjs
var scaffoldJSFS embed.FS

// scaffoldJS are the files of each opt-in front end, under scaffoldjs/<js>:
// each replaces the default file at its path or adds one.
var scaffoldJS = map[string][]scaffoldFile{
	"importmap": loadTemplates(scaffoldJSFS, "scaffoldjs/importmap"),
	"vite":      loadTemplates(scaffoldJSFS, "scaffoldjs/vite"),
}

// scaffoldJSRemoved are the default files a front end has no use for.
var scaffoldJSRemoved = map[string][]string{
	"importmap": {"resources/js/app.js"},
	"vite":      {"resources/css/app.css", "resources/js/app.js"},
}

// scaffoldJSIgnored are the .gitignore lines a front end adds.
var scaffoldJSIgnored = map[string]string{
	"vite": "web/node_modules/\nweb/dist/\n",
}

func scaffoldReplacer(name, module string, v scaffoldVariant) *strings.Replacer {
	return strings.NewReplacer("{{name}}", name, "{{module}}", module, "{{pm}}", v.pm)
}

// scaffoldTemplatesWith is scaffoldTemplatesFor with the front end of v.
func scaffoldTemplatesWith(v scaffoldVariant) []scaffoldFile {
	if v.template == siteTemplate {
		return scaffoldSite
	}
	files := scaffoldFrontEnd(v)
	if v.template == "agent" {
		return withAgent(files)
	}
	return files
}

func scaffoldFrontEnd(v scaffoldVariant) []scaffoldFile {
	base := scaffoldTemplatesFor(v.single)
	overlay := scaffoldJS[v.js]
	if len(overlay) == 0 {
		return base
	}
	replaced := map[string]string{}
	for _, t := range overlay {
		replaced[t.path] = t.content
	}
	out := make([]scaffoldFile, 0, len(base)+len(overlay))
	for _, t := range base {
		switch c, ok := replaced[t.path]; {
		case slices.Contains(scaffoldJSRemoved[v.js], t.path):
		case ok:
			out = append(out, scaffoldFile{t.path, c})
			delete(replaced, t.path)
		case t.path == ".gitignore":
			out = append(out, scaffoldFile{t.path, t.content + scaffoldJSIgnored[v.js]})
		default:
			out = append(out, t)
		}
	}
	for _, t := range overlay {
		if _, ok := replaced[t.path]; ok {
			out = append(out, t)
		}
	}
	return out
}

func loadScaffoldTemplates() []scaffoldFile { return loadTemplates(scaffoldFS, "scaffold") }

// loadTemplates reads every file under dir in fsys, named by its path
// below dir minus its .tmpl suffix.
func loadTemplates(fsys embed.FS, dir string) []scaffoldFile {
	var out []scaffoldFile
	err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fsys.ReadFile(p)
		if err != nil {
			return err
		}
		rel := strings.TrimSuffix(strings.TrimPrefix(p, dir+"/"), ".tmpl")
		out = append(out, scaffoldFile{rel, string(b)})
		return nil
	})
	if err != nil {
		panic(err)
	}
	return out
}
