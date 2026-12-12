package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"fletch.page/cli"
)

const modUsage = `usage:
  fletch mod sync [--dir <app>] [--dry-run] [--json]
                  point go.mod's replaces at every module of a local Fletch checkout, then go mod tidy`

// BuildHint is advice for a go build failure that comes from go.work,
// go.mod or go.sum, not from the source.
type BuildHint struct {
	// Text is the one-line hint, starting with "Hint:".
	Text string `json:"text"`
	// LocalRoot is the local Fletch checkout go.mod replaces, when the
	// hint is about it.
	LocalRoot string `json:"local_root,omitempty"`
	// Missing lists the checkout's modules that go.mod does not replace.
	Missing []string `json:"missing,omitempty"`
}

func (h *BuildHint) String() string {
	if h == nil {
		return ""
	}
	return h.Text
}

var moduleSyncMarkers = []string{
	"missing go.sum entry",
	"no required module provides package",
	"updates to go.mod needed",
	"updates to go.sum needed",
	"cannot find module providing",
	"go.mod file not found",
}

// goDiagPrefixRE is what precedes a module diagnostic's text on its line:
// an optional "vet: ", an optional file position, an optional "go: ".
var goDiagPrefixRE = regexp.MustCompile(`^(?:vet: )?(?:\S+?\.go:\d+(?::\d+)?: )?(?:go: )?`)

// isModuleSyncError reports whether a line of out starts with one of go's
// module diagnostics. Text inside a compiler message that merely quotes one
// does not count.
func isModuleSyncError(out string) bool {
	for line := range strings.Lines(out) {
		line = strings.ToLower(strings.TrimSpace(line))
		rest := line[len(goDiagPrefixRE.FindString(line)):]
		if slices.ContainsFunc(moduleSyncMarkers, func(m string) bool { return strings.HasPrefix(rest, m) }) {
			return true
		}
	}
	return false
}

// Go reports a directory for a single package and a directory prefix for recursive patterns.
var workspaceMembershipRE = regexp.MustCompile(`(?m)^(?:go: )?(?:pattern .+?: )?` +
	`(?:(?:current directory|directory .+) (?:` +
	`is contained in a module that is not one of the workspace modules listed in go\.work\.(?: You can add the module to the workspace using:)?|` +
	`outside modules listed in go\.work or their selected dependencies)|` +
	`directory prefix .+ does not contain modules listed in go\.work or their selected dependencies)\r?$`)

// diagnoseGoBuildError returns a hint for workspace membership and module
// sync errors, and nil for other failures. With a local
// replace of the Fletch module in appDir's go.mod, it names the checkout's
// modules that are not replaced yet.
func diagnoseGoBuildError(appDir, stderr string) *BuildHint {
	if workspaceMembershipRE.MatchString(stderr) {
		return &BuildHint{Text: "Hint: the active go.work excludes this directory. Check 'go env GOMOD GOWORK'. " +
			"If the app belongs in that workspace, run 'go work use ./path/to/app' from its root. " +
			"Otherwise prefix this command with GOWORK=off."}
	}
	if !isModuleSyncError(stderr) {
		return nil
	}
	if root, ok := localFletchRoot(appDir); ok {
		if missing := missingLocalReplaces(appDir, root); len(missing) > 0 {
			return &BuildHint{
				Text: fmt.Sprintf("Hint: your local Fletch checkout (%s) added submodules not yet replaced in go.mod (%s). Run 'fletch mod sync'.",
					root, strings.Join(missing, ", ")),
				LocalRoot: root,
				Missing:   missing,
			}
		}
	}
	return &BuildHint{Text: "Hint: go.mod / go.sum is out of sync. Run 'go mod tidy' (or 'fletch mod sync')."}
}

type goReplace struct {
	Old, OldVersion string
	New, NewVersion string
}

// parseGoModReplaces lists the replace directives of go.mod source, from
// single-line and block forms, with comments and quotes removed.
func parseGoModReplaces(src string) []goReplace {
	var out []goReplace
	inBlock := false
	for line := range strings.Lines(src) {
		toks := goModTokens(line)
		if len(toks) == 0 {
			continue
		}
		switch {
		case inBlock && toks[0] == ")":
			inBlock = false
			continue
		case !inBlock && toks[0] == "replace" && len(toks) == 2 && toks[1] == "(":
			inBlock = true
			continue
		case !inBlock && toks[0] == "replace":
			toks = toks[1:]
		case !inBlock:
			continue
		}
		arrow := slices.Index(toks, "=>")
		if arrow < 1 || arrow == len(toks)-1 {
			continue
		}
		l, r := toks[:arrow], toks[arrow+1:]
		rep := goReplace{Old: l[0], New: r[0]}
		if len(l) > 1 {
			rep.OldVersion = l[1]
		}
		if len(r) > 1 {
			rep.NewVersion = r[1]
		}
		out = append(out, rep)
	}
	return out
}

// goModTokens splits one go.mod line into tokens by go.mod's lexical rules:
// "//" starts a comment outside quotes, double-quoted strings use Go escapes,
// backtick strings are raw, and quoted tokens come back unquoted.
func goModTokens(line string) []string {
	var toks []string
	for i := 0; i < len(line); {
		c := line[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case strings.HasPrefix(line[i:], "//"):
			return toks
		case c == '"':
			j := i + 1
			for j < len(line) && line[j] != '"' {
				if line[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(line) {
				return toks
			}
			if u, err := strconv.Unquote(line[i : j+1]); err == nil {
				toks = append(toks, u)
			} else {
				toks = append(toks, line[i+1:j])
			}
			i = j + 1
		case c == '`':
			j := strings.IndexByte(line[i+1:], '`')
			if j < 0 {
				return toks
			}
			toks = append(toks, line[i+1:i+1+j])
			i += j + 2
		case c == '(' || c == ')':
			toks = append(toks, string(c))
			i++
		default:
			j := i
			for j < len(line) && !strings.ContainsRune(" \t\r\n()\"`", rune(line[j])) && !strings.HasPrefix(line[j:], "//") {
				if strings.HasPrefix(line[j:], "=>") && j > i {
					break
				}
				if strings.HasPrefix(line[j:], "=>") {
					j += 2
					break
				}
				j++
			}
			toks = append(toks, line[i:j])
			i = j
		}
	}
	return toks
}

// localFletchRootIn is the directory the go.mod source replaces the Fletch
// module with, resolved against appDir, and whether that replace is a
// filesystem path. rel is the path as written.
func localFletchRootIn(appDir, src string) (abs, rel string, ok bool) {
	for _, r := range parseGoModReplaces(src) {
		if r.Old != fletchModule || r.NewVersion != "" || !isLocalPath(r.New) {
			continue
		}
		rel = r.New
		abs = rel
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(appDir, filepath.FromSlash(rel))
		}
		return filepath.Clean(abs), rel, true
	}
	return "", "", false
}

// localFletchRoot is the path go.mod replaces the Fletch module with, as
// written there.
func localFletchRoot(appDir string) (string, bool) {
	src, err := os.ReadFile(filepath.Join(appDir, "go.mod"))
	if err != nil {
		return "", false
	}
	_, rel, ok := localFletchRootIn(appDir, string(src))
	return rel, ok
}

// fletchSubmodule is a module under a local Fletch checkout.
type fletchSubmodule struct {
	Module string
	Dir    string
}

// discoverFletchSubmodules lists the modules under root other than root
// itself and the fletch command module, skipping examples, bench,
// testdata, and dot directories.
func discoverFletchSubmodules(root string) ([]fletchSubmodule, error) {
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	var out []fletchSubmodule
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if p != root {
			switch name := d.Name(); {
			case name == "examples", name == "bench", name == "testdata", strings.HasPrefix(name, "."):
				return filepath.SkipDir
			}
			if mod := moduleAt(p); strings.HasPrefix(mod, fletchModule+"/") && mod != fletchModule+"/fletch" {
				out = append(out, fletchSubmodule{Module: mod, Dir: p})
			}
		}
		return nil
	})
	slices.SortFunc(out, func(a, b fletchSubmodule) int { return strings.Compare(a.Module, b.Module) })
	return out, err
}

// missingLocalReplaces lists, sorted, the modules of the checkout at root
// (as written in go.mod) that go.mod in appDir does not replace.
func missingLocalReplaces(appDir, root string) []string {
	src, err := os.ReadFile(filepath.Join(appDir, "go.mod"))
	if err != nil {
		return nil
	}
	abs := root
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(appDir, filepath.FromSlash(root))
	}
	subs, err := discoverFletchSubmodules(filepath.Clean(abs))
	if err != nil {
		return nil
	}
	have := map[string]bool{}
	for _, r := range parseGoModReplaces(string(src)) {
		have[r.Old] = true
	}
	var missing []string
	for _, s := range subs {
		if !have[s.Module] {
			missing = append(missing, s.Module)
		}
	}
	return missing
}

// goBuildFailure is a failed go build whose output is kept whole, with the
// go.mod hint when it applies.
type goBuildFailure struct {
	Err error
	// What is the step that failed, such as "building the app".
	What   string
	Output string
	Hint   *BuildHint
}

func newGoBuildFailure(appDir string, err error, out []byte) *goBuildFailure {
	return &goBuildFailure{Err: err, What: "building the app", Output: strings.TrimSpace(string(out)), Hint: diagnoseGoBuildError(appDir, string(out))}
}

func (e *goBuildFailure) Error() string {
	s := fmt.Sprintf("%s: %v\n%s", e.What, e.Err, e.Output)
	if e.Hint != nil {
		s += "\n" + e.Hint.Text
	}
	return s
}

func (e *goBuildFailure) Unwrap() error { return e.Err }

type modReplaceChange struct {
	Module string `json:"module"`
	Target string `json:"target"`
	Was    string `json:"was,omitempty"`
	// WasVersion is the version of the replaced directive's left side, so
	// an update touches that directive and no other.
	WasVersion string `json:"was_version,omitempty"`
}

type modSyncResult struct {
	Dir       string             `json:"dir"`
	DryRun    bool               `json:"dry_run"`
	LocalRoot string             `json:"local_root,omitempty"`
	Added     []modReplaceChange `json:"added"`
	Updated   []modReplaceChange `json:"updated"`
	Tidy      string             `json:"tidy"`
	TidyError string             `json:"tidy_error,omitempty"`
}

// planModSync works out the replaces a local Fletch checkout needs, from the
// go.mod source. With no local replace the plan is empty.
func planModSync(appDir, src string) (*modSyncResult, error) {
	res := &modSyncResult{Dir: appDir, Added: []modReplaceChange{}, Updated: []modReplaceChange{}}
	abs, rel, ok := localFletchRootIn(appDir, src)
	if !ok {
		return res, legacyFletchError(src)
	}
	res.LocalRoot = rel
	if moduleAt(abs) != fletchModule {
		return nil, fmt.Errorf("replace %s => %s: that directory does not hold module %s", fletchModule, rel, fletchModule)
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		abs = r
	}
	subs, err := discoverFletchSubmodules(abs)
	if err != nil {
		return nil, err
	}
	current := map[string][]goReplace{}
	for _, r := range parseGoModReplaces(src) {
		if r.NewVersion == "" && isLocalPath(r.New) {
			current[r.Old] = append(current[r.Old], r)
		}
	}
	allReplaced := map[string]bool{}
	for _, r := range parseGoModReplaces(src) {
		allReplaced[r.Old] = true
	}
	for _, s := range subs {
		suffix, err := filepath.Rel(abs, s.Dir)
		if err != nil {
			return nil, err
		}
		target := replaceTarget(rel, filepath.ToSlash(suffix))
		cur := current[s.Module]
		switch {
		case len(cur) > 0:
			for _, c := range cur {
				if !sameDir(appDir, c.New, target) {
					res.Updated = append(res.Updated, modReplaceChange{Module: s.Module, Target: target, Was: c.New, WasVersion: c.OldVersion})
				}
			}
		case allReplaced[s.Module]:
			// Replaced with a version or a remote module on purpose.
		default:
			res.Added = append(res.Added, modReplaceChange{Module: s.Module, Target: target})
		}
	}
	return res, nil
}

// replaceTarget joins the checkout path as written in go.mod with a
// slash-separated suffix, keeping relative paths relative with the ./ or
// ../ prefix that go.mod requires.
func replaceTarget(root, suffix string) string {
	joined := root + "/" + suffix
	if filepath.IsAbs(filepath.FromSlash(root)) || (len(root) > 1 && root[1] == ':') {
		return strings.ReplaceAll(filepath.ToSlash(filepath.Clean(filepath.FromSlash(joined))), "//", "/")
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(joined)))
	if !strings.HasPrefix(clean, "../") && clean != ".." {
		clean = "./" + clean
	}
	return clean
}

func sameDir(appDir, a, b string) bool {
	abs := func(p string) string {
		p = filepath.FromSlash(p)
		if !filepath.IsAbs(p) {
			p = filepath.Join(appDir, p)
		}
		return filepath.Clean(p)
	}
	return abs(a) == abs(b)
}

// applyModReplaces writes the planned replaces into the go.mod of appDir.
func applyModReplaces(ctx context.Context, appDir string, res *modSyncResult) error {
	for _, c := range slices.Concat(res.Added, res.Updated) {
		old := c.Module
		if c.WasVersion != "" {
			old += "@" + c.WasVersion
		}
		args := []string{"mod", "edit", "-replace=" + old + "=" + c.Target}
		if c.WasVersion == "" {
			if raw, err := os.ReadFile(filepath.Join(appDir, "go.mod")); err == nil {
				for _, r := range parseGoModReplaces(string(raw)) {
					if r.Old == c.Module && r.OldVersion != "" {
						dst := r.New
						if r.NewVersion != "" {
							dst += "@" + r.NewVersion
						}
						args = append(args, "-replace="+r.Old+"@"+r.OldVersion+"="+dst)
					}
				}
			}
		}
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = appDir
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("go %s: %v\n%s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
		}
	}
	return nil
}

func goModTidy(ctx context.Context, appDir string) error {
	cmd := exec.CommandContext(ctx, "go", "mod", "tidy")
	cmd.Dir = appDir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return errors.New(strings.TrimSpace(out.String()))
	}
	return nil
}

// modSync makes go.mod and go.sum match the app's imports: it replaces
// every module of a local Fletch checkout, when go.mod has one, then runs
// go mod tidy. With dryRun it writes nothing.
func modSync(ctx context.Context, appDir string, dryRun bool) (*modSyncResult, error) {
	src, err := os.ReadFile(filepath.Join(appDir, "go.mod"))
	if err != nil {
		return nil, err
	}
	res, err := planModSync(appDir, string(src))
	if err != nil {
		return nil, err
	}
	res.DryRun = dryRun
	if dryRun {
		res.Tidy = "skipped (dry run)"
		return res, nil
	}
	if err := applyModReplaces(ctx, appDir, res); err != nil {
		return res, err
	}
	if err := goModTidy(ctx, appDir); err != nil {
		res.Tidy, res.TidyError = "failed", err.Error()
		return res, nil
	}
	res.Tidy = "ok"
	return res, nil
}

func printModSync(w io.Writer, res *modSyncResult) {
	st := cli.StyleFor(w)
	if res.LocalRoot != "" {
		fmt.Fprintf(w, "local Fletch checkout: %s\n", st.Cyan(res.LocalRoot))
		for _, c := range res.Added {
			fmt.Fprintf(w, "  %s replace %s => %s\n", st.Green("+"), c.Module, c.Target)
		}
		for _, c := range res.Updated {
			fmt.Fprintf(w, "  %s replace %s => %s (was %s)\n", st.Yellow("~"), c.Module, c.Target, c.Was)
		}
		if len(res.Added)+len(res.Updated) == 0 {
			fmt.Fprintln(w, "  "+st.Dim("every module is already replaced"))
		}
	} else {
		fmt.Fprintln(w, st.Dim("no local Fletch replace in go.mod"))
	}
	switch res.Tidy {
	case "ok":
		fmt.Fprintln(w, "go mod tidy: "+st.Green("ok"))
	case "failed":
		fmt.Fprintln(w, "go mod tidy: "+st.Red("failed"))
		fmt.Fprintln(w, indentLines(res.TidyError))
	default:
		fmt.Fprintln(w, "go mod tidy: "+st.Dim(res.Tidy))
	}
}

func modCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "sync" {
		fmt.Fprintln(stderr, modUsage)
		return 2
	}
	fl := newFlags("mod sync", stderr)
	dir := fl.String("dir", ".", "the app directory (holds go.mod)")
	dryRun := fl.Bool("dry-run", false, "show the replaces without writing go.mod or running go mod tidy")
	asJSON := fl.Bool("json", false, "print the result as JSON")
	if err := fl.Parse(interspersed(args[1:], "dry-run", "json")); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, modUsage)
		return 2
	}
	res, err := modSync(ctx, *dir, *dryRun)
	if err != nil {
		fmt.Fprintln(stderr, "fletch mod sync:", err)
		return 1
	}
	if *asJSON {
		if code := writeValue(stdout, stderr, res); code != 0 {
			return code
		}
	} else {
		printModSync(stdout, res)
	}
	if res.Tidy == "failed" {
		return 1
	}
	return 0
}
