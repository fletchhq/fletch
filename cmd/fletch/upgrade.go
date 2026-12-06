package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/assets/pipeline"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cli"
)

const upgradeUsage = `usage:
  fletch upgrade [--dry-run] [--json] [--to <version>] [--fletch-path <checkout>]
                 [--no-tidy] [--skip-gen] [--skip-ax] [--skip-check]
                 [--write-conflicts] [--adopt]`

const upgradeConflictsDir = ".fletch/upgrade-conflicts"

type upgradeOptions struct {
	dryRun, asJSON, noTidy, skipGen, skipAX, skipCheck, writeConflicts, adopt bool
	to, fletchPath                                                            string
}

type upgradeFile struct {
	Path string `json:"path"`
	Diff string `json:"diff,omitempty"`
	Note string `json:"note,omitempty"`
}

type upgradeConflict struct {
	Path         string         `json:"path"`
	Hunks        []ConflictHunk `json:"hunks"`
	NewFile      string         `json:"new_file"`
	PatchFile    string         `json:"patch_file"`
	WroteMarkers bool           `json:"wrote_markers"`
	Action       string         `json:"action"`
	Diff         string         `json:"diff"`
}

type upgradeCheck struct {
	Ran         bool            `json:"ran"`
	OK          bool            `json:"ok"`
	Errors      int             `json:"errors"`
	Warnings    int             `json:"warnings"`
	Diagnostics []ax.Diagnostic `json:"diagnostics,omitempty"`
}

type goModChange struct {
	Changed bool   `json:"changed"`
	Diff    string `json:"diff,omitempty"`
}

type upgradeReport struct {
	DryRun        bool              `json:"dry_run"`
	Adopt         bool              `json:"adopt"`
	FromVersion   string            `json:"from_version"`
	ToVersion     string            `json:"to_version"`
	GoMod         *goModChange      `json:"go_mod,omitempty"`
	LocalReplaces *modSyncResult    `json:"local_replaces,omitempty"`
	Unchanged     []string          `json:"unchanged"`
	Updated       []upgradeFile     `json:"updated"`
	Merged        []upgradeFile     `json:"merged"`
	Added         []upgradeFile     `json:"added"`
	Regenerated   []string          `json:"regenerated"`
	Removed       []string          `json:"removed"`
	Kept          []upgradeFile     `json:"kept"`
	NeedsReview   []upgradeFile     `json:"needs_review"`
	Conflicts     []upgradeConflict `json:"conflicts"`
	Steps         map[string]string `json:"steps"`
	Warnings      []string          `json:"warnings"`
	Check         *upgradeCheck     `json:"check"`
	// UpgradeSkill is the temporary agent skill with the steps left to
	// finish, written when the Fletch version changed.
	UpgradeSkill string `json:"upgrade_skill,omitempty"`
}

func newUpgradeReport() *upgradeReport {
	return &upgradeReport{
		Unchanged: []string{}, Updated: []upgradeFile{}, Merged: []upgradeFile{}, Added: []upgradeFile{},
		Regenerated: []string{}, Removed: []string{}, Kept: []upgradeFile{}, NeedsReview: []upgradeFile{}, Conflicts: []upgradeConflict{},
		Steps: map[string]string{}, Warnings: []string{},
	}
}

// upgradeCmd brings an app's scaffold-owned files up to this Fletch's
// templates: untouched files are replaced, edited files are merged 3-way
// against the base recorded in .fletch/scaffold.json, and anything that
// cannot merge is reported and left alone.
func upgradeCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("upgrade", stderr)
	var o upgradeOptions
	fl.BoolVar(&o.dryRun, "dry-run", false, "show the plan and diffs without writing files")
	fl.BoolVar(&o.asJSON, "json", false, "print the report as JSON")
	fl.StringVar(&o.to, "to", "", "set github.com/fletchhq/fletch* requirements in go.mod to this version")
	fl.StringVar(&o.fletchPath, "fletch-path", "", "point go.mod's local replaces at this Fletch checkout")
	fl.BoolVar(&o.noTidy, "no-tidy", false, "skip go mod tidy")
	fl.BoolVar(&o.skipGen, "skip-gen", false, "skip fletch gen")
	fl.BoolVar(&o.skipAX, "skip-ax", false, "skip fletch ax sync")
	fl.BoolVar(&o.skipCheck, "skip-check", false, "skip the final fletch check")
	fl.BoolVar(&o.writeConflicts, "write-conflicts", false, "write conflict markers into files that cannot merge")
	fl.BoolVar(&o.adopt, "adopt", false, "start tracking an app created before .fletch/scaffold.json existed")
	bools := []string{"dry-run", "json", "no-tidy", "skip-gen", "skip-ax", "skip-check", "write-conflicts", "adopt"}
	if err := fl.Parse(interspersed(args, bools...)); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, upgradeUsage)
		return 2
	}
	rep := newUpgradeReport()
	rep.DryRun, rep.Adopt, rep.ToVersion = o.dryRun, o.adopt, fletch.Version
	code, err := runUpgrade(ctx, o, rep)
	if err != nil {
		fmt.Fprintln(stderr, "fletch upgrade:", err)
		return 1
	}
	if o.asJSON {
		writeValue(stdout, stderr, rep)
	} else {
		printUpgrade(stdout, rep)
	}
	return code
}

func runUpgrade(ctx context.Context, o upgradeOptions, rep *upgradeReport) (int, error) {
	m, err := readScaffoldManifest(".")
	haveManifest := err == nil
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return 0, fmt.Errorf("read %s: %w", scaffoldManifestPath, err)
	case !haveManifest && !o.adopt:
		return 0, fmt.Errorf("%s not found: this app predates it; run fletch upgrade --adopt first", scaffoldManifestPath)
	case haveManifest && o.adopt:
		return 0, fmt.Errorf("%s already exists: run fletch upgrade without --adopt", scaffoldManifestPath)
	}
	if o.adopt {
		return 0, adoptApp(o, rep)
	}
	rep.FromVersion = m.FletchVersion
	rep.Steps = map[string]string{}

	goModChanged := false
	if o.to != "" || o.fletchPath != "" {
		changed, diff, err := upgradeGoMod(&m, o)
		if err != nil {
			return 0, err
		}
		goModChanged = changed
		rep.GoMod = &goModChange{Changed: changed, Diff: diff}
	}
	local, err := upgradeLocalReplaces(ctx, o)
	if err != nil {
		return 0, err
	}
	if local != nil {
		rep.LocalReplaces = local
		goModChanged = goModChanged || len(local.Added)+len(local.Updated) > 0
	}

	editable, generated := scaffoldTargetsWith(m.Name, m.Module, m.variant())
	next := m
	next.Files = map[string]scaffoldBase{}
	next.FletchVersion = fletch.Version
	next.Generated = generated

	paths := map[string]bool{}
	for p := range m.Files {
		paths[p] = true
	}
	for p := range editable {
		paths[p] = true
	}
	for _, p := range slices.Sorted(mapKeys(paths)) {
		if err := upgradeFileStep(o, rep, &m, &next, p, editable); err != nil {
			return 0, err
		}
	}

	if o.dryRun {
		for _, s := range []string{"tidy", "gen", "ax_sync", "check"} {
			rep.Steps[s] = "skipped (dry run)"
		}
		if !o.skipAX {
			planSkillUpgrade(ctx, rep)
		}
		return upgradeExit(rep), nil
	}

	if goModChanged && !o.noTidy {
		var out, errOut bytes.Buffer
		cmd := exec.CommandContext(ctx, "go", "mod", "tidy")
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Run(); err != nil {
			rep.Steps["tidy"] = "failed"
			rep.Warnings = append(rep.Warnings, "go mod tidy failed: "+strings.TrimSpace(errOut.String()))
		} else {
			rep.Steps["tidy"] = "ok"
		}
	} else {
		rep.Steps["tidy"] = "skipped"
	}

	before := hashGenerated()
	var genOut, genErr bytes.Buffer
	if o.skipGen {
		rep.Steps["gen"] = "skipped"
	} else if code := gen(ctx, nil, &genOut, &genErr); code != 0 {
		rep.Steps["gen"] = "failed"
		rep.Warnings = append(rep.Warnings, "fletch gen failed: "+strings.TrimSpace(genErr.String()))
	} else {
		rep.Steps["gen"] = "ok"
	}
	if o.skipAX {
		rep.Steps["ax_sync"] = "skipped"
	} else if code := axSync(ctx, nil, &genOut, &genErr); code != 0 {
		rep.Steps["ax_sync"] = "failed"
		rep.Warnings = append(rep.Warnings, "fletch ax sync failed: "+strings.TrimSpace(genErr.String()))
	} else {
		rep.Steps["ax_sync"] = "ok"
	}
	after := hashGenerated()
	for p, h := range after {
		if before[p] != h {
			rep.Regenerated = append(rep.Regenerated, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			rep.Removed = append(rep.Removed, p)
		}
	}
	slices.Sort(rep.Regenerated)
	slices.Sort(rep.Removed)

	if o.skipCheck {
		rep.Steps["check"] = "skipped"
	} else {
		rep.Check = runUpgradeCheck(ctx)
		rep.Steps["check"] = "ok"
		if !rep.Check.OK {
			rep.Steps["check"] = "failed"
		}
	}

	if err := writeScaffoldManifest(".", next); err != nil {
		return 0, err
	}
	if rep.FromVersion != "" && rep.FromVersion != rep.ToVersion {
		wrote, err := ax.WriteUpgradeSkill(".", rep.FromVersion, rep.ToVersion, upgradeSkillBody(rep))
		if err != nil {
			rep.Warnings = append(rep.Warnings, "upgrade skill: "+err.Error())
		} else if len(wrote) > 0 {
			rep.UpgradeSkill = wrote[0]
		}
	}
	return upgradeExit(rep), nil
}

// upgradeSkillBody turns the upgrade report into the steps an agent takes
// to finish the upgrade.
func upgradeSkillBody(r *upgradeReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Finish the Fletch upgrade from %s to %s\n\n", r.FromVersion, r.ToVersion)
	b.WriteString("`fletch upgrade` brought the scaffold up to date. Work through this list; the next `fletch ax sync` removes this skill.\n")
	if len(r.Conflicts) > 0 {
		b.WriteString("\n## Conflicts to resolve first\n\n")
		for _, c := range r.Conflicts {
			fmt.Fprintf(&b, "- `%s`: %d conflicting hunk(s). The new scaffold version is `%s` and the patch `%s`. %s\n", c.Path, len(c.Hunks), c.NewFile, c.PatchFile, c.Action)
		}
	}
	var review []string
	for _, f := range slices.Concat(r.Merged, r.NeedsReview) {
		note := ""
		if f.Note != "" {
			note = " (" + f.Note + ")"
		}
		review = append(review, "- `"+f.Path+"`"+note)
	}
	if len(review) > 0 {
		b.WriteString("\n## Files to review\n\nThese merged your edits with the new scaffold or need a look:\n\n" + strings.Join(review, "\n") + "\n")
	}
	if len(r.Warnings) > 0 {
		b.WriteString("\n## Warnings from the upgrade\n\n")
		for _, w := range r.Warnings {
			fmt.Fprintf(&b, "- %s\n", w)
		}
	}
	if r.Check != nil && (r.Check.Errors > 0 || r.Check.Warnings > 0) {
		fmt.Fprintf(&b, "\n## fletch check\n\nAfter the upgrade it reported %d error(s) and %d warning(s); fix them first.\n", r.Check.Errors, r.Check.Warnings)
	}
	b.WriteString("\n## Steps\n\n")
	b.WriteString("1. Resolve the conflicts and review the files above.\n")
	b.WriteString("2. Run `fletch gen`, then `go build ./...` and `go test ./...`.\n")
	b.WriteString("3. Run `fletch check --json` until it reports no errors.\n")
	b.WriteString("4. For each subsystem the app uses, read what changed with `fletch docs search \"<topic>\"`; `fletch docs show stability` lists the frozen and experimental APIs.\n")
	b.WriteString("5. Run `fletch ax sync`; it refreshes the agent files and removes this skill.\n")
	return b.String()
}

func upgradeExit(rep *upgradeReport) int {
	if len(rep.Conflicts) > 0 || (rep.Check != nil && !rep.Check.OK) {
		return 1
	}
	return 0
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// upgradeFileStep applies the decision matrix to one scaffold-owned file.
func upgradeFileStep(o upgradeOptions, rep *upgradeReport, m, next *scaffoldManifest, p string, editable map[string]string) error {
	target, inTarget := editable[p]
	baseEntry, inBase := m.Files[p]
	base := baseEntry.Content
	disk := filepath.FromSlash(p)
	raw, readErr := os.ReadFile(disk)
	exists := readErr == nil
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		return readErr
	}
	local := string(raw)
	keepBase := func() {
		if inBase {
			next.Files[p] = baseEntry
		}
	}
	write := func(content string) error {
		if o.dryRun {
			return nil
		}
		perm := os.FileMode(0o644)
		if st, err := os.Stat(disk); err == nil {
			perm = st.Mode().Perm()
		}
		if err := os.MkdirAll(filepath.Dir(disk), 0o755); err != nil {
			return err
		}
		return os.WriteFile(disk, []byte(content), perm)
	}
	clearConflict := func() {
		if !o.dryRun {
			os.Remove(filepath.Join(upgradeConflictsDir, disk+".new"))
			os.Remove(filepath.Join(upgradeConflictsDir, disk+".patch"))
		}
	}
	defer func() {
		if !slices.ContainsFunc(rep.Conflicts, func(c upgradeConflict) bool { return c.Path == p }) {
			clearConflict()
		}
	}()

	switch {
	case !inTarget:
		rep.Kept = append(rep.Kept, upgradeFile{Path: p, Note: "no longer part of the scaffold; no longer tracked"})
	case !inBase && !exists:
		if err := write(target); err != nil {
			return err
		}
		rep.Added = append(rep.Added, upgradeFile{Path: p, Diff: UnifiedDiff("/dev/null", "b/"+p, "", target, 3)})
		next.Files[p] = newScaffoldBase(target)
	case !inBase && local == target:
		rep.Unchanged = append(rep.Unchanged, p)
		next.Files[p] = newScaffoldBase(target)
	case !inBase:
		rep.NeedsReview = append(rep.NeedsReview, upgradeFile{Path: p, Note: "exists locally but the scaffold never recorded it; compare with the template by hand"})
	case !exists && base == target:
		rep.Kept = append(rep.Kept, upgradeFile{Path: p, Note: "deleted locally; template unchanged, left deleted"})
		keepBase()
	case !exists:
		rep.NeedsReview = append(rep.NeedsReview, upgradeFile{Path: p, Note: "deleted locally but the template changed; not restored"})
		keepBase()
	case local == target:
		rep.Unchanged = append(rep.Unchanged, p)
		next.Files[p] = newScaffoldBase(target)
	case local == base:
		if err := write(target); err != nil {
			return err
		}
		rep.Updated = append(rep.Updated, upgradeFile{Path: p, Diff: UnifiedDiff("a/"+p, "b/"+p, local, target, 3)})
		next.Files[p] = newScaffoldBase(target)
	case base == target:
		rep.Kept = append(rep.Kept, upgradeFile{Path: p, Note: "edited locally; template unchanged"})
		keepBase()
	default:
		res := Merge3(base, local, target)
		if res.Clean() {
			if err := write(res.Text); err != nil {
				return err
			}
			rep.Merged = append(rep.Merged, upgradeFile{Path: p, Diff: UnifiedDiff("a/"+p, "b/"+p, local, res.Text, 3)})
			next.Files[p] = newScaffoldBase(target)
			return nil
		}
		c := upgradeConflict{
			Path:      p,
			Hunks:     res.Conflicts,
			NewFile:   filepath.ToSlash(filepath.Join(upgradeConflictsDir, disk+".new")),
			PatchFile: filepath.ToSlash(filepath.Join(upgradeConflictsDir, disk+".patch")),
			Diff:      UnifiedDiff("a/"+p+" (scaffold base)", "b/"+p+" (new scaffold)", base, target, 3),
		}
		if !o.dryRun {
			for f, content := range map[string]string{c.NewFile: target, c.PatchFile: c.Diff} {
				if err := os.MkdirAll(filepath.Dir(filepath.FromSlash(f)), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.FromSlash(f), []byte(content), 0o644); err != nil {
					return err
				}
			}
		}
		if o.writeConflicts {
			if err := write(res.Text); err != nil {
				return err
			}
			c.WroteMarkers = !o.dryRun
			c.Action = fmt.Sprintf("resolve the %d conflict block(s) marked in %s, then run fletch upgrade again", len(res.Conflicts), p)
		} else {
			c.Action = fmt.Sprintf("%s is untouched: port the changes in %s by hand (or rerun with --write-conflicts to get markers), then run fletch upgrade again", p, c.PatchFile)
		}
		rep.Conflicts = append(rep.Conflicts, c)
		keepBase()
	}
	return nil
}

// rewrittenGoMod is go.mod as --to and --fletch-path would leave it, with
// the root path those flags name.
func rewrittenGoMod(o upgradeOptions) (src, out, root string, err error) {
	b, err := os.ReadFile("go.mod")
	if err != nil {
		return "", "", "", err
	}
	src = string(b)
	if o.fletchPath != "" {
		if root, err = filepath.Abs(o.fletchPath); err != nil {
			return "", "", "", err
		}
		if got := moduleAt(root); got != fletchModule {
			return "", "", "", fmt.Errorf("--fletch-path %s holds module %q, not %s", o.fletchPath, got, fletchModule)
		}
		root = filepath.ToSlash(root)
	}
	return src, rewriteFletchGoMod(src, o.to, root), root, nil
}

// upgradeLocalReplaces replaces the modules of the local Fletch checkout
// that go.mod does not replace yet. A dry run only plans them, against
// the go.mod that --to and --fletch-path would write.
func upgradeLocalReplaces(ctx context.Context, o upgradeOptions) (*modSyncResult, error) {
	_, out, _, err := rewrittenGoMod(upgradeOptions{dryRun: true, to: o.to, fletchPath: o.fletchPath})
	if err != nil {
		return nil, err
	}
	if !o.dryRun {
		b, err := os.ReadFile("go.mod")
		if err != nil {
			return nil, err
		}
		out = string(b)
	}
	res, err := planModSync(".", out)
	if err != nil || res.LocalRoot == "" {
		return nil, err
	}
	res.DryRun = o.dryRun
	res.Tidy = "skipped"
	if !o.dryRun {
		if err := applyModReplaces(ctx, ".", res); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// upgradeGoMod edits go.mod for --to and --fletch-path.
func upgradeGoMod(m *scaffoldManifest, o upgradeOptions) (bool, string, error) {
	src, out, root, err := rewrittenGoMod(o)
	if err != nil {
		return false, "", err
	}
	if out == src {
		return false, "", nil
	}
	if !o.dryRun {
		if err := os.WriteFile("go.mod", []byte(out), 0o644); err != nil {
			return false, "", err
		}
		if root != "" {
			m.FletchPath = root
		}
	}
	return true, UnifiedDiff("a/go.mod", "b/go.mod", src, out, 3), nil
}

func isFletchModule(mod string) bool {
	return mod == fletchModule || strings.HasPrefix(mod, fletchModule+"/")
}

var goModLineRE = regexp.MustCompile(`^(\s*)((?:require|replace)\s+)?(\S+)(\s+\S+)?(.*)$`)

// rewriteFletchGoMod sets the version of every fletchhq requirement to
// version, and points every fletchhq replace at root, when they are given.
func rewriteFletchGoMod(src, version, root string) string {
	var out strings.Builder
	section := ""
	replaced := map[string]bool{}
	var required []string
	for line := range strings.Lines(src) {
		body := strings.TrimRight(line, "\r\n")
		trim := strings.TrimSpace(body)
		switch {
		case trim == "require (":
			section = "require"
		case trim == "replace (":
			section = "replace"
		case trim == ")":
			section = ""
		}
		kind := section
		switch {
		case strings.HasPrefix(trim, "require ") && !strings.HasPrefix(trim, "require ("):
			kind = "require"
		case strings.HasPrefix(trim, "replace ") && !strings.HasPrefix(trim, "replace ("):
			kind = "replace"
		}
		if kind == "" || trim == "require (" || trim == "replace (" || trim == ")" || strings.HasPrefix(trim, "//") {
			out.WriteString(line)
			continue
		}
		mt := goModLineRE.FindStringSubmatch(body)
		if mt == nil || !isFletchModule(mt[3]) {
			out.WriteString(line)
			continue
		}
		indent, kw, mod := mt[1], mt[2], mt[3]
		eol := line[len(body):]
		switch {
		case kind == "require" && !strings.Contains(body, "=>"):
			required = append(required, mod)
			if version != "" && strings.TrimSpace(mt[4]) != "" {
				fmt.Fprintf(&out, "%s%s%s %s%s%s", indent, kw, mod, version, mt[5], eol)
				continue
			}
		case kind == "replace" && root != "":
			if _, rhs, ok := strings.Cut(body, "=>"); !ok || !isLocalPath(strings.TrimSpace(rhs)) {
				break
			}
			replaced[mod] = true
			fmt.Fprintf(&out, "%s%s%s => %s%s", indent, kw, mod, root+strings.TrimPrefix(mod, fletchModule), eol)
			continue
		}
		out.WriteString(line)
	}
	res := out.String()
	if root != "" {
		var missing []string
		for _, mod := range append([]string{fletchModule}, required...) {
			if replaced[mod] || slices.Contains(missing, mod) {
				continue
			}
			dir := root + strings.TrimPrefix(mod, fletchModule)
			if _, err := os.Stat(filepath.Join(filepath.FromSlash(dir), "go.mod")); err != nil {
				continue
			}
			missing = append(missing, mod)
		}
		if len(missing) > 0 {
			if !strings.HasSuffix(res, "\n") {
				res += "\n"
			}
			res += "\nreplace (\n"
			for _, mod := range missing {
				res += fmt.Sprintf("\t%s => %s\n", mod, root+strings.TrimPrefix(mod, fletchModule))
			}
			res += ")\n"
		}
	}
	return res
}

// adoptApp starts tracking an app made before the manifest existed. It
// writes only .fletch/scaffold.json: files that match the current scaffold
// are recorded as clean, edited ones are recorded with the current scaffold
// as their base, so a later upgrade merges instead of overwriting.
func adoptApp(o upgradeOptions, rep *upgradeReport) error {
	modSrc, err := os.ReadFile("go.mod")
	if err != nil {
		return fmt.Errorf("--adopt needs the app's go.mod: %w", err)
	}
	module := ""
	for line := range strings.Lines(string(modSrc)) {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "module" {
			module = strings.Trim(f[1], `"`)
			break
		}
	}
	if module == "" {
		return errors.New("go.mod has no module line")
	}
	name := inferAppName(module)
	v := adoptVariant()
	m := newScaffoldManifestWith(name, module, o.fletchPath, v)
	rep.FromVersion = "(untracked)"
	editable, _ := scaffoldTargetsWith(name, module, v)
	for _, p := range slices.Sorted(mapKeys(editable)) {
		raw, err := os.ReadFile(filepath.FromSlash(p))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			rep.NeedsReview = append(rep.NeedsReview, upgradeFile{Path: p, Note: "missing locally; not restored"})
		case err != nil:
			return err
		case string(raw) == editable[p]:
			rep.Unchanged = append(rep.Unchanged, p)
		default:
			rep.Kept = append(rep.Kept, upgradeFile{Path: p, Note: "customized; left untouched, current scaffold recorded as its base"})
		}
	}
	rep.Steps["adopt"] = "initialized " + scaffoldManifestPath
	if o.dryRun {
		rep.Steps["adopt"] = "would initialize " + scaffoldManifestPath
		return nil
	}
	return writeScaffoldManifest(".", m)
}

var appNameCandidate = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// inferAppName finds the name `fletch new` used: the one command under cmd/,
// else the module's last element, else the directory's.
func inferAppName(module string) string {
	if entries, err := os.ReadDir("cmd"); err == nil {
		var names []string
		for _, e := range entries {
			if e.IsDir() {
				if _, err := os.Stat(filepath.Join("cmd", e.Name(), "main.go")); err == nil {
					names = append(names, e.Name())
				}
			}
		}
		if len(names) == 1 {
			return names[0]
		}
	}
	last := module[strings.LastIndex(module, "/")+1:]
	if appNameCandidate.MatchString(last) {
		return last
	}
	wd, _ := os.Getwd()
	return filepath.Base(wd)
}

// planSkillUpgrade reports, for a dry run, the managed skills fletch ax
// sync would rewrite or prune, Fletch's and the ecosystem modules'.
func planSkillUpgrade(ctx context.Context, rep *upgradeReport) {
	set, err := appSkillSet(ctx)
	if err != nil {
		rep.Warnings = append(rep.Warnings, "planning the skills failed: "+err.Error())
		return
	}
	plan, err := ax.PlanSkillSet(".", set)
	if err != nil {
		rep.Warnings = append(rep.Warnings, "planning the skills failed: "+err.Error())
		return
	}
	for _, st := range plan {
		switch st.State {
		case ax.SkillStale, ax.SkillMissing:
			rep.Regenerated = append(rep.Regenerated, st.Path)
		case ax.SkillRetired:
			rep.Removed = append(rep.Removed, st.Path)
		}
	}
}

func hashGenerated() map[string]string {
	out := map[string]string{}
	_ = filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".fletch", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		rel := filepath.ToSlash(p)
		_, isSkill := skillDir(rel)
		if !isSkill && !isGeneratedOnly(rel, "") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || (isSkill && !isGeneratedOnly(rel, string(b))) {
			return nil
		}
		out[rel] = newScaffoldBase(string(b)).SHA256
		return nil
	})
	return out
}

func runUpgradeCheck(ctx context.Context) *upgradeCheck {
	var out, errOut bytes.Buffer
	checkCmd(ctx, []string{"--json"}, &out, &errOut)
	c := &upgradeCheck{Ran: true, OK: true}
	var diags []ax.Diagnostic
	if err := json.Unmarshal(out.Bytes(), &diags); err != nil {
		c.OK = false
		c.Errors = 1
		return c
	}
	for _, d := range diags {
		switch d.Severity {
		case ax.SeverityError:
			c.Errors++
		default:
			c.Warnings++
		}
	}
	c.OK = c.Errors == 0
	c.Diagnostics = diags
	return c
}

func printUpgrade(w io.Writer, r *upgradeReport) {
	title := "fletch upgrade"
	if r.Adopt {
		title += " --adopt"
	}
	if r.DryRun {
		title += " (dry run: nothing written)"
	}
	st := cli.StyleFor(w)
	fmt.Fprintf(w, "%s: %s -> %s\n", st.Bold(title), r.FromVersion, st.Green(r.ToVersion))
	if r.GoMod != nil {
		if r.GoMod.Changed {
			fmt.Fprintf(w, "\n%s\n%s", st.Bold("go.mod:"), indentLines(r.GoMod.Diff))
		} else {
			fmt.Fprintf(w, "\n%s %s\n", st.Bold("go.mod:"), st.Dim("already up to date"))
		}
	}
	if lr := r.LocalReplaces; lr != nil && len(lr.Added)+len(lr.Updated) > 0 {
		fmt.Fprintf(w, "\n%s\n", st.Bold(fmt.Sprintf("local Fletch replaces (%s):", lr.LocalRoot)))
		for _, c := range lr.Added {
			fmt.Fprintf(w, "  %s %s => %s\n", st.Green("+"), c.Module, c.Target)
		}
		for _, c := range lr.Updated {
			fmt.Fprintf(w, "  %s %s => %s (was %s)\n", st.Yellow("~"), c.Module, c.Target, c.Was)
		}
	}
	section := func(label string, files []upgradeFile) {
		if len(files) == 0 {
			return
		}
		fmt.Fprintf(w, "\n%s\n", st.Bold(fmt.Sprintf("%s (%d):", label, len(files))))
		for _, f := range files {
			fmt.Fprintf(w, "  %s", st.Cyan(f.Path))
			if f.Note != "" {
				fmt.Fprintf(w, "  %s", st.Dim("("+f.Note+")"))
			}
			fmt.Fprintln(w)
			if f.Diff != "" {
				fmt.Fprint(w, indentLines(f.Diff))
			}
		}
	}
	section("Updated", r.Updated)
	section("Merged (patched)", r.Merged)
	section("Added", r.Added)
	paths := func(label string, ps []string) {
		if len(ps) == 0 {
			return
		}
		fmt.Fprintf(w, "\n%s\n", st.Bold(fmt.Sprintf("%s (%d):", label, len(ps))))
		for _, p := range ps {
			fmt.Fprintf(w, "  %s\n", st.Cyan(p))
		}
	}
	paths("Regenerated", r.Regenerated)
	paths("Removed", r.Removed)
	section("Kept", r.Kept)
	section("Needs review", r.NeedsReview)
	if len(r.Conflicts) > 0 {
		fmt.Fprintf(w, "\n%s\n", st.Bold(st.Red(fmt.Sprintf("Could not auto-apply (%d):", len(r.Conflicts)))))
		for _, c := range r.Conflicts {
			fmt.Fprintf(w, "  %s: %d conflict(s)\n", st.Cyan(c.Path), len(c.Hunks))
			for _, h := range c.Hunks {
				fmt.Fprintf(w, "    line %d (yours) / %d (new scaffold):\n", h.LocalStart, h.TargetStart)
				for _, l := range h.Local {
					fmt.Fprintf(w, "      %s  %s\n", st.Red("- yours:"), l)
				}
				for _, l := range h.Target {
					fmt.Fprintf(w, "      %s %s\n", st.Green("+ scaffold:"), l)
				}
			}
			fmt.Fprintf(w, "    new version: %s\n    patch:       %s\n    action:      %s\n", c.NewFile, c.PatchFile, c.Action)
		}
	}
	for _, wn := range r.Warnings {
		fmt.Fprintf(w, "\n%s %s\n", st.Yellow("warning:"), wn)
	}
	if r.Check != nil {
		fmt.Fprintf(w, "\ncheck: %d error(s), %d warning(s)\n", r.Check.Errors, r.Check.Warnings)
	}
	if r.UpgradeSkill != "" {
		fmt.Fprintf(w, "\nagent skill: %s (the next fletch ax sync removes it)\n", st.Cyan(r.UpgradeSkill))
	}
	fmt.Fprintf(w, "\n%s\n", st.Dim(fmt.Sprintf("unchanged: %d file(s)", len(r.Unchanged))))
}

func indentLines(s string) string {
	var b strings.Builder
	for l := range strings.Lines(s) {
		b.WriteString("    " + l)
	}
	return b.String()
}

func isLocalPath(s string) bool {
	return strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "/") || filepath.IsAbs(s) || (len(s) > 1 && s[1] == ':')
}

func pathExists(p string) bool { _, err := os.Stat(p); return err == nil }

var viteRuntimeRE = regexp.MustCompile(`assets\.ViteRuntime\("(npm|pnpm|bun)"\)`)

// adoptVariant guesses the fletch new flags of an untracked app in the
// working directory from its files.
func adoptVariant() scaffoldVariant {
	v := scaffoldVariant{single: pathExists("config/app.yaml") && !pathExists("config/database.yaml"), js: "esbuild"}
	assetsGo, _ := os.ReadFile(filepath.Join("bootstrap", "assets.go"))
	switch {
	case pathExists(filepath.Join("web", "vite.config.ts")) || strings.Contains(string(assetsGo), "assets.Vite("):
		v.js = "vite"
		if m := viteRuntimeRE.FindStringSubmatch(string(assetsGo)); m != nil {
			v.pm = m[1]
		} else if v.pm = pipeline.DetectViteRuntime("web"); v.pm == "" {
			v.pm = "npm"
		}
	case strings.Contains(string(assetsGo), "assets.ImportMap("):
		v.js = "importmap"
	}
	if pathExists(filepath.Join("modules", "assistant", "bot.go")) {
		v.template = "agent"
	}
	if pathExists(filepath.Join("bootstrap", "static.go")) && pathExists(filepath.Join("modules", "site", "module.go")) {
		v.template = siteTemplate
	}
	return v
}
