package runner

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceMembershipHint(t *testing.T) {
	parent := t.TempDir()
	app := filepath.Join(parent, "app")
	const work = "go 1.27\nuse ./other\n"
	upPut(t, parent, "go.work", work)
	upPut(t, parent, "other/go.mod", "module other\ngo 1.27\n")
	upPut(t, app, "go.mod", "module demo\ngo 1.27\n")
	upPut(t, app, "demo.go", "package demo\n")
	run := func(dir, mode string, args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GOWORK="+mode, "GOPROXY=off")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, target := range []string{".", "./..."} {
		out, err := run(app, "auto", "build", target)
		if err == nil {
			t.Fatalf("go build %s unexpectedly succeeded", target)
		}
		for _, stderr := range []string{out, "go: updates to go.mod needed\n" + out} {
			hint := diagnoseGoBuildError(app, stderr).String()
			for _, want := range []string{"go env GOMOD GOWORK", "go work use ./path/to/app", "GOWORK=off"} {
				if !strings.Contains(hint, want) || strings.Contains(hint, "go env -w") {
					t.Fatalf("output %q: got hint %q, want %q", stderr, hint, want)
				}
			}
		}
		if hint := diagnoseGoBuildError(app, "demo.go:5:1: cannot use \""+strings.TrimSpace(out)+"\" as int"); hint != nil {
			t.Errorf("quoted output: %v", hint)
		}
	}
	if got := upGet(t, filepath.Join(parent, "go.work")); got != work {
		t.Fatalf("workspace changed: %q", got)
	}
	if out, err := run(app, "off", "build", "."); err != nil {
		t.Fatalf("standalone: %v: %s", err, out)
	}
	if out, err := run(parent, "auto", "work", "use", "./app"); err != nil {
		t.Fatalf("use: %v: %s", err, out)
	}
	if out, err := run(app, "auto", "build", "."); err != nil {
		t.Fatalf("workspace: %v: %s", err, out)
	}
}

func TestWorkspaceScaffolds(t *testing.T) {
	root := scaffoldRoot(t)
	for _, template := range []string{"web", "agent", "site"} {
		for _, local := range []bool{false, true} {
			mode := "published"
			if local {
				mode = "local"
			}
			t.Run(template+"/"+mode, func(t *testing.T) {
				dir := t.TempDir()
				args := []string{"new", "demo", "--dir", dir}
				if template == "site" {
					args = append(args, "--site")
				} else {
					args = append(args, "--template", template)
				}
				if local {
					args = append(args, "--fletch-path", root)
				}
				if _, errOut, code := runCLI(t, args...); code != 0 {
					t.Fatal(errOut)
				}
				m, err := readScaffoldManifest(dir)
				if err != nil {
					t.Fatal(err)
				}
				t.Chdir(dir)
				guide := upGet(t, "WORKSPACE.md")
				if m.Files["WORKSPACE.md"] != newScaffoldBase(guide) || (m.FletchPath != "") != local {
					t.Fatal("incorrect workspace guide base or checkout path")
				}
				for _, want := range []string{"go env GOMOD GOWORK", "GOWORK=off CGO_ENABLED=0 go mod tidy -diff", "--fletch-path", "fletch mod sync --dry-run"} {
					if !strings.Contains(guide, want) {
						t.Errorf("guide lacks %q", want)
					}
				}
				if !local && template == "web" {
					upPut(t, dir, "WORKSPACE.md", guide+"Local setup\n")
					upPut(t, dir, "README.md", "Local readme\n")
					runUpgradeJSON(t, fastUpgrade, 0)
					if upGet(t, "WORKSPACE.md") != guide+"Local setup\n" || upGet(t, "README.md") != "Local readme\n" {
						t.Fatal("upgrade replaced local notes")
					}
				}
			})
		}
	}
}
