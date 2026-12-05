package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/config"
)

const configUsage = `usage:
  fletch config show [--env <name>] [--json]
  fletch config check [--env <name>] [--json]
  fletch config env-example [--write]`

func configCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, configUsage)
		return 2
	}
	switch args[0] {
	case "show":
		return configShow(ctx, args[1:], stdout, stderr)
	case "check":
		return configCheck(ctx, args[1:], stdout, stderr)
	case "env-example":
		return configEnvExample(args[1:], stdout, stderr)
	}
	fmt.Fprintln(stderr, configUsage)
	return 2
}

// configDir is where the project's config lives, relative to its root.
const configDir = "config"

func directConfigOptions(env string) []config.Option {
	opts := []config.Option{config.WithDir(configDir)}
	if env != "" {
		opts = append(opts, config.WithEnv(env))
	}
	return opts
}

func configEnvVars(env string) []string {
	if env == "" {
		return nil
	}
	return []string{"FLETCH_ENV=" + env}
}

func reportFromAX(c ax.ConfigInspect) *config.Report {
	r := &config.Report{Env: c.Env, LoadedFiles: c.LoadedFiles, Entries: make([]config.Entry, len(c.Entries))}
	for i, e := range c.Entries {
		r.Entries[i] = config.Entry(e)
	}
	return r.Redacted()
}

func axFromReport(r *config.Report) *ax.ConfigInspect {
	r = r.Redacted()
	out := &ax.ConfigInspect{Env: r.Env, LoadedFiles: r.LoadedFiles, Entries: make([]ax.ConfigEntry, len(r.Entries))}
	for i, e := range r.Entries {
		out.Entries[i] = ax.ConfigEntry(e)
	}
	if out.LoadedFiles == nil {
		out.LoadedFiles = []string{}
	}
	return out
}

// fallbackConfigInspect is the config section built from the config files
// alone, for an app that does not pass its report to WithConfigReport. It
// is nil when there is no config directory.
func fallbackConfigInspect() *ax.ConfigInspect {
	if fi, err := os.Stat(configDir); err != nil || !fi.IsDir() {
		return nil
	}
	rep, _ := config.Inspect(directConfigOptions("")...)
	if rep == nil {
		return nil
	}
	return axFromReport(rep)
}

// appConfigReport asks the app for the report it gave WithConfigReport. ok
// is false when the app has none or cannot be asked; err then says why when
// there is an app at all.
func appConfigReport(ctx context.Context, stderr io.Writer, env string) (rep *config.Report, ok bool, err error) {
	src, pkg, err := detectApp()
	if err != nil || !src.answersInspect() {
		return nil, false, err
	}
	bin, err := ensureAppBinary(ctx, stderr, pkg)
	if err != nil {
		return nil, false, err
	}
	var sec ax.ConfigInspect
	if err := runInspectEnv(ctx, bin, "config", configEnvVars(env), &sec); err != nil {
		return nil, false, err
	}
	if sec.Env == "" && len(sec.Entries) == 0 {
		return nil, false, nil
	}
	return reportFromAX(sec), true, nil
}

func firstLine(err error) string {
	var ie *inspectError
	if errors.As(err, &ie) && strings.TrimSpace(ie.Stderr) != "" {
		return strings.TrimSpace(strings.SplitN(strings.TrimSpace(ie.Stderr), "\n", 2)[0])
	}
	return strings.TrimSpace(strings.SplitN(err.Error(), "\n", 2)[0])
}

type configShowView struct {
	Env         string         `json:"env"`
	Via         string         `json:"via"`
	LoadedFiles []string       `json:"loaded_files"`
	Entries     []config.Entry `json:"entries"`
	// Error says why the command fails although it printed what it could.
	Error *ax.ToolError `json:"error,omitempty"`
}

func configShow(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("config show", stderr)
	env := fl.String("env", "", "environment name (default FLETCH_ENV, APP_ENV, then development)")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() != 0 {
		if *asJSON {
			writeJSONError(stdout, "bad_arguments", &ax.ToolError{Code: "bad_arguments", Message: "usage: fletch config show [--env <name>] [--json]"})
		} else {
			fmt.Fprintln(stderr, configUsage)
		}
		return 2
	}
	rep, ok, appErr := appConfigReport(ctx, stderr, *env)
	var loadErr error
	via := "app"
	if !ok {
		via = "files"
		if appErr != nil {
			fmt.Fprintf(stderr, "fletch config show: the app did not report its config (%s); showing the config files only\n", firstLine(appErr))
		}
		if fi, err := os.Stat(configDir); err != nil || !fi.IsDir() {
			if *asJSON {
				writeJSONError(stdout, "no_config", &ax.ToolError{Code: "no_config", Message: "no " + configDir + "/ directory here", Hint: "run it in the project root"})
			} else {
				fmt.Fprintf(stderr, "fletch config show: no %s/ directory here: run it in the project root\n", configDir)
			}
			return 1
		}
		rep, loadErr = config.Inspect(directConfigOptions(*env)...)
		if loadErr != nil {
			fmt.Fprintln(stderr, "fletch config show:", loadErr)
		}
		if rep == nil {
			if *asJSON {
				writeJSONError(stdout, "config_invalid", loadErr)
			}
			return 1
		}
		rep = rep.Redacted()
	}
	view := configShowView{Env: rep.Env, Via: via, LoadedFiles: rep.LoadedFiles, Entries: rep.Entries}
	if view.LoadedFiles == nil {
		view.LoadedFiles = []string{}
	}
	if view.Entries == nil {
		view.Entries = []config.Entry{}
	}
	// The partial report is still printed, but a load problem such as a
	// missing master key, or an app that failed to load its typed config,
	// fails the command.
	code := 0
	if *asJSON {
		switch {
		case loadErr != nil:
			view.Error = &ax.ToolError{Code: "config_invalid", Message: loadErr.Error(), Hint: "run fletch config check for every problem"}
		case appErr != nil:
			view.Error = &ax.ToolError{Code: "app_config_failed", Message: firstLine(appErr), Hint: "the values shown come from the config files only"}
		}
		code = writeValue(stdout, stderr, view)
	} else {
		printConfig(stdout, view)
	}
	if loadErr != nil || appErr != nil {
		return 1
	}
	return code
}

func printConfig(w io.Writer, v configShowView) {
	how := "the app's typed config report"
	if v.Via == "files" {
		how = "the config files, without struct defaults or env tags"
	}
	fmt.Fprintf(w, "env: %s\nfrom: %s\n", v.Env, how)
	if len(v.LoadedFiles) == 0 {
		fmt.Fprintln(w, "files: none")
	} else {
		fmt.Fprintln(w, "files:")
		for _, f := range v.LoadedFiles {
			fmt.Fprintf(w, "  %s\n", f)
		}
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PATH\tVALUE\tSOURCE\tENV VAR")
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	for _, e := range v.Entries {
		val := e.Value
		if val == "" {
			val = `""`
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Path, singleLine(val), dash(e.Source), dash(e.EnvVar))
	}
	tw.Flush()
}

func singleLine(s string) string {
	return strings.NewReplacer("\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s)
}

func configCheck(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("config check", stderr)
	env := fl.String("env", "", "environment name (default FLETCH_ENV, APP_ENV, then development)")
	asJSON := fl.Bool("json", false, "print the result as JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() != 0 {
		if *asJSON {
			writeJSONError(stdout, "bad_arguments", &ax.ToolError{Code: "bad_arguments", Message: "usage: fletch config check [--env <name>] [--json]"})
		} else {
			fmt.Fprintln(stderr, configUsage)
		}
		return 2
	}
	var problems []string
	add := func(p string) {
		if p = strings.TrimSpace(p); p != "" && !slices.Contains(problems, p) {
			problems = append(problems, p)
		}
	}

	files := 0
	entries := 0
	envName := *env
	if fi, err := os.Stat(configDir); err != nil || !fi.IsDir() {
		add("no " + configDir + "/ directory here: run it in the project root")
	} else {
		rep, err := config.Inspect(directConfigOptions(*env)...)
		var verr *config.ValidationError
		switch {
		case errors.As(err, &verr):
			for _, fe := range verr.Errors {
				add(fe.Error())
			}
		case err != nil:
			add(err.Error())
		}
		if rep != nil {
			files, entries, envName = len(rep.LoadedFiles), len(rep.Entries), rep.Env
		}
	}

	typed := false
	switch src, pkg, err := detectApp(); {
	case err != nil:
		add(err.Error())
	case src.answersInspect():
		bin, err := ensureAppBinary(ctx, stderr, pkg)
		if err != nil {
			add("app: " + firstLine(err))
			break
		}
		var sec ax.ConfigInspect
		switch err := runInspectEnv(ctx, bin, "config", configEnvVars(*env), &sec); {
		case err == nil:
			typed = sec.Env != "" || len(sec.Entries) > 0
			if typed {
				files, entries, envName = len(sec.LoadedFiles), len(sec.Entries), sec.Env
			}
		default:
			for _, p := range appConfigProblems(err, problems) {
				add(p)
			}
		}
	}

	if len(problems) > 0 {
		summary := fmt.Sprintf("config check failed: %d problem%s", len(problems), pluralS(len(problems)))
		if *asJSON {
			writeValue(stdout, stderr, configCheckFailure{
				Error:    ax.ToolError{Code: "config_invalid", Message: summary, Hint: "fix each problem, then run fletch config check again"},
				Problems: problems,
			})
			return 1
		}
		fmt.Fprintln(stderr, summary)
		for _, p := range problems {
			fmt.Fprintf(stderr, "  - %s\n", p)
		}
		return 1
	}
	scope := "typed config validated by the app"
	if !typed {
		scope = "config files only; the app reports no typed config (see fletch.WithConfigReport)"
	}
	if *asJSON {
		return writeValue(stdout, stderr, configCheckResult{OK: true, Env: envName, Entries: entries, Files: files, Typed: typed})
	}
	fmt.Fprintf(stdout, "config OK: env %s, %d entries, %d files; %s\n", envName, entries, files, scope)
	return 0
}

// configCheckResult is `fletch config check --json` when the config is
// valid. Typed is true when the app validated its typed config.
type configCheckResult struct {
	OK      bool   `json:"ok"`
	Env     string `json:"env"`
	Entries int    `json:"entries"`
	Files   int    `json:"files"`
	Typed   bool   `json:"typed"`
}

// configCheckFailure is `fletch config check --json` when it is not.
type configCheckFailure struct {
	Error    ax.ToolError `json:"error"`
	Problems []string     `json:"problems"`
}

const (
	codeConfigYAML = "W0601"
	codeConfigLoad = "W0602"
)

var yamlLineRE = regexp.MustCompile(`\bline (\d+)\b`)

// checkConfig loads root's config directory the way the app would, without
// running it, and reports each problem: W0601 for YAML that does not parse,
// W0602 for anything else (interpolation, credentials, a bad value).
func checkConfig(root string) []ax.Diagnostic {
	dir := filepath.Join(root, configDir)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil
	}
	_, err := config.Inspect(config.WithDir(dir))
	if err == nil {
		return nil
	}
	var fes []*config.FieldError
	if verr, ok := errors.AsType[*config.ValidationError](err); ok {
		fes = verr.Errors
	} else {
		fes = []*config.FieldError{{Err: err}}
	}
	var out []ax.Diagnostic
	for _, fe := range fes {
		msg := ""
		if fe.Err != nil {
			msg = fe.Err.Error()
		}
		d := ax.Diagnostic{Code: codeConfigLoad, Severity: ax.SeverityWarning, File: configDir, Message: msg,
			Hint: "fix the value, then run fletch config check"}
		if fe.Path != "" {
			d.Message = fe.Path + ": " + msg
		}
		if _, file, ok := strings.Cut(fe.Source, ":"); ok {
			if rel, err := filepath.Rel(root, file); err == nil && !strings.HasPrefix(rel, "..") {
				d.File = filepath.ToSlash(rel)
			}
		}
		if strings.HasPrefix(msg, "yaml: ") {
			d.Code, d.Hint = codeConfigYAML, "fix the YAML syntax at that line, then run fletch config check"
		}
		if m := yamlLineRE.FindStringSubmatch(msg); m != nil {
			d.Line, _ = strconv.Atoi(m[1])
		}
		if d.Line > 0 {
			d.Col = 1
		}
		out = append(out, d)
	}
	return out
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

var problemLineRE = regexp.MustCompile(`^\s+- (.+)$`)

// appConfigProblems turns a failed app start into problem lines: the
// entries of a "config: N problems:" list, or the app's first stderr line,
// leaving out what known already says.
func appConfigProblems(err error, known []string) []string {
	var ie *inspectError
	text := err.Error()
	if errors.As(err, &ie) {
		text = ie.Stderr
	}
	var out []string
	for line := range strings.Lines(text) {
		if m := problemLineRE.FindStringSubmatch(strings.TrimRight(line, "\n")); m != nil {
			out = append(out, m[1])
		}
	}
	if len(out) == 0 {
		line := strings.TrimSpace(firstLine(err))
		if line == "" {
			return nil
		}
		if i := strings.Index(line, "config: "); i >= 0 {
			line = line[i+len("config: "):]
		}
		out = []string{line}
	}
	return slices.DeleteFunc(out, func(p string) bool {
		return slices.ContainsFunc(known, func(k string) bool { return k == p || strings.HasSuffix(p, k) || strings.HasSuffix(k, p) })
	})
}

// envVarSpec is one environment variable of .env.example.
type envVarSpec struct {
	name     string
	def      string
	hasDef   bool
	secret   bool
	required map[string]bool
}

var placeholderRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::([-?])([^}]*))?\}`)

func configEnvExample(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("config env-example", stderr)
	write := fl.Bool("write", false, "write .env.example in the project root")
	if err := fl.Parse(interspersed(args, "write")); err != nil || fl.NArg() != 0 {
		fmt.Fprintln(stderr, configUsage)
		return 2
	}
	vars := map[string]*envVarSpec{}
	get := func(name string) *envVarSpec {
		v := vars[name]
		if v == nil {
			v = &envVarSpec{name: name, required: map[string]bool{}, secret: config.IsSensitiveName(name)}
			vars[name] = v
		}
		return v
	}
	if err := scanConfigGo(get); err != nil {
		fmt.Fprintln(stderr, "fletch config env-example:", err)
		return 1
	}
	enc, err := scanConfigYAML(get)
	if err != nil {
		fmt.Fprintln(stderr, "fletch config env-example:", err)
		return 1
	}
	if enc {
		get("FLETCH_MASTER_KEY").secret = true
	}
	out := renderEnvExample(vars)
	if !*write {
		_, _ = io.WriteString(stdout, out)
		return 0
	}
	if err := os.WriteFile(".env.example", []byte(out), 0o644); err != nil {
		fmt.Fprintln(stderr, "fletch config env-example:", err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote .env.example (%d variables)\n", len(vars))
	return 0
}

// scanConfigGo reads the struct tags of config/*.go. A struct reached
// through a secret field (by tag, by type, or by name) marks every env var
// under it secret, through embedded, nested, and named struct types.
func scanConfigGo(get func(string) *envVarSpec) error {
	entries, err := os.ReadDir(configDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(configDir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files = append(files, f)
	}
	sc := &configGoScan{get: get, types: map[string]ast.Expr{}, seen: map[structVisit]bool{}}
	for _, f := range files {
		for _, d := range f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.TYPE {
				for _, spec := range gd.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok {
						sc.types[ts.Name.Name] = ts.Type
					}
				}
			}
		}
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if st, ok := n.(*ast.StructType); ok {
				sc.walk(st, false)
			}
			return true
		})
	}
	return nil
}

type structVisit struct {
	st     *ast.StructType
	secret bool
}

type configGoScan struct {
	get   func(string) *envVarSpec
	types map[string]ast.Expr
	seen  map[structVisit]bool
}

func (sc *configGoScan) walk(st *ast.StructType, parentSecret bool) {
	k := structVisit{st, parentSecret}
	if sc.seen[k] {
		return
	}
	sc.seen[k] = true
	for _, fld := range st.Fields.List {
		var tag reflect.StructTag
		if fld.Tag != nil {
			if raw, err := strconv.Unquote(fld.Tag.Value); err == nil {
				tag = reflect.StructTag(raw)
			}
		}
		secret := parentSecret || tag.Get("secret") == "true"
		if len(fld.Names) > 0 {
			yamlName, _, _ := strings.Cut(tag.Get("yaml"), ",")
			secret = secret || holdsSecretExpr(fld.Type) || config.IsSensitiveName(yamlName) ||
				slices.ContainsFunc(fld.Names, func(n *ast.Ident) bool { return config.IsSensitiveName(n.Name) })
		}
		if name := tag.Get("env"); name != "" {
			sc.record(sc.get(name), tag, secret)
		}
		if child := sc.structOf(fld.Type); child != nil {
			sc.walk(child, secret)
		}
	}
}

func (sc *configGoScan) record(v *envVarSpec, tag reflect.StructTag, secret bool) {
	if def, ok := tag.Lookup("default"); ok && !v.hasDef {
		v.def, v.hasDef = def, true
	}
	switch req := tag.Get("required"); req {
	case "", "false":
	case "true", "always":
		v.required["required"] = true
	case "prod":
		v.required["required in production"] = true
	case "nondev":
		v.required["required outside development"] = true
	default:
		v.required["required ("+req+")"] = true
	}
	if secret {
		v.secret = true
	}
}

// structOf finds the struct a field type decodes into: an inline struct or
// a struct type declared in the package, through pointers, slices, arrays,
// maps, and type aliases.
func (sc *configGoScan) structOf(e ast.Expr) *ast.StructType {
	for range 32 {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ArrayType:
			e = x.Elt
		case *ast.MapType:
			e = x.Value
		case *ast.ParenExpr:
			e = x.X
		case *ast.StructType:
			return x
		case *ast.Ident:
			t, ok := sc.types[x.Name]
			if !ok {
				return nil
			}
			e = t
		default:
			return nil
		}
	}
	return nil
}

// holdsSecretExpr reports whether a field type is config.Secret or holds
// one: *Secret, []Secret, [N]Secret, map[K]Secret, nested any number deep.
func holdsSecretExpr(e ast.Expr) bool {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ArrayType:
			e = x.Elt
		case *ast.MapType:
			e = x.Value
		case *ast.ParenExpr:
			e = x.X
		case *ast.Ident:
			return x.Name == "Secret"
		case *ast.SelectorExpr:
			return x.Sel.Name == "Secret"
		default:
			return false
		}
	}
}

// scanConfigYAML reads the ${VAR:-default} and ${VAR:?message}
// placeholders of config/**/*.yaml. It reports whether the config dir holds
// encrypted credentials.
func scanConfigYAML(get func(string) *envVarSpec) (encrypted bool, err error) {
	if _, err := os.Stat(configDir); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	err = filepath.WalkDir(configDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(p, ".yaml.enc") {
			encrypted = true
			return nil
		}
		if !isYAMLFile(p) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		scope := ""
		if rel, _ := filepath.Rel(configDir, p); filepath.Dir(rel) == "environments" {
			scope = strings.TrimSuffix(strings.TrimSuffix(filepath.Base(rel), ".yaml"), ".yml")
		}
		for line := range strings.Lines(string(b)) {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			// "$$" is a literal dollar, so "$${VAR}" is not a placeholder.
			l := strings.ReplaceAll(line, "$$", "\x00\x00")
			for _, m := range placeholderRE.FindAllStringSubmatchIndex(l, -1) {
				name, op, arg := l[m[2]:m[3]], "", ""
				if m[4] >= 0 {
					op, arg = l[m[4]:m[5]], l[m[6]:m[7]]
				}
				v := get(name)
				switch op {
				case "-":
					if !v.hasDef {
						v.def, v.hasDef = arg, true
					}
				case "?":
					if scope != "" {
						v.required["required in "+scope] = true
					} else {
						v.required["required"] = true
					}
				}
			}
		}
		return nil
	})
	return encrypted, err
}

func isYAMLFile(p string) bool { return strings.HasSuffix(p, ".yaml") || strings.HasSuffix(p, ".yml") }

func renderEnvExample(vars map[string]*envVarSpec) string {
	groups := map[string][]*envVarSpec{}
	for name, v := range vars {
		g, _, found := strings.Cut(name, "_")
		if !found {
			g = "GENERAL"
		}
		groups[g] = append(groups[g], v)
	}
	names := make([]string, 0, len(groups))
	for g := range groups {
		names = append(names, g)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# Generated by `fletch config env-example`. Copy to .env and fill in the values.\n")
	b.WriteString("# Secrets are left empty here; never commit real values.\n")
	for _, g := range names {
		vs := groups[g]
		sort.Slice(vs, func(i, j int) bool { return vs[i].name < vs[j].name })
		fmt.Fprintf(&b, "\n# %s\n", g)
		for _, v := range vs {
			// A default holding a URL password is a secret too: it must not be
			// written to a file meant to be committed.
			secret := v.secret || v.hasDef && config.HasURLPassword(v.def)
			var notes []string
			if secret {
				notes = append(notes, "secret")
			}
			notes = append(notes, slices.Sorted(mapKeys(v.required))...)
			if len(notes) > 0 {
				fmt.Fprintf(&b, "# %s\n", strings.Join(notes, ", "))
			}
			val := ""
			if v.hasDef && !secret {
				val = quoteDotEnv(v.def)
			}
			fmt.Fprintf(&b, "%s=%s\n", v.name, val)
		}
	}
	return b.String()
}

// quoteDotEnv quotes a default that a dotenv parser would otherwise cut or
// expand.
func quoteDotEnv(s string) string {
	if !strings.ContainsAny(s, " \t#\"'$\\\n") {
		return s
	}
	if !strings.ContainsAny(s, "'\n") {
		return "'" + s + "'"
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}
