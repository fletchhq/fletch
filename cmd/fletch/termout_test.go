package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/cli"
)

func TestHelpStylingFollowsTheTerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	t.Chdir(t.TempDir())
	plain, _, _ := runCLI(t, "help")
	if strings.Contains(plain, "\x1b[") || !strings.Contains(plain, usage) {
		t.Fatalf("piped help is not the plain usage text:\n%q", plain)
	}
	t.Setenv("CLICOLOR_FORCE", "1")
	styled, _, _ := runCLI(t, "help")
	if !strings.Contains(styled, "\x1b[36mfletch upgrade\x1b[0m") {
		t.Errorf("styled help does not highlight commands:\n%q", styled)
	}
	if cli.StripANSI(styled) != plain {
		t.Errorf("styled help differs from the plain text once escapes are removed")
	}
	t.Setenv("NO_COLOR", "1")
	if out, _, _ := runCLI(t, "help"); strings.Contains(out, "\x1b[") {
		t.Errorf("NO_COLOR help has ANSI escapes")
	}
}

func TestUpgradeReportStylingAndJSON(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	conflictingApp(t)
	plain, _, _ := runCLI(t, "upgrade", "--dry-run", "--no-tidy", "--skip-gen", "--skip-ax", "--skip-check")
	if strings.Contains(plain, "\x1b[") {
		t.Fatalf("piped upgrade report has ANSI escapes:\n%q", plain)
	}
	t.Setenv("CLICOLOR_FORCE", "1")
	styled, _, _ := runCLI(t, "upgrade", "--dry-run", "--no-tidy", "--skip-gen", "--skip-ax", "--skip-check")
	if !strings.Contains(styled, "\x1b[") || cli.StripANSI(styled) != plain {
		t.Errorf("styled report is unstyled, or differs from the plain one:\n%s\n---\n%s", styled, plain)
	}
	out, _, _ := runCLI(t, "upgrade", "--dry-run", "--json", "--no-tidy", "--skip-gen", "--skip-ax", "--skip-check")
	if strings.Contains(out, "\x1b[") || !json.Valid([]byte(out)) {
		t.Errorf("upgrade --json with forced color is not pure JSON:\n%q", out)
	}
}

func TestCheckJSONIsPureWithForcedColor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "1")
	fletchApp(t, map[string]string{"main.go": appMain})
	out, errOut, code := runCLI(t, "check", "--json", "--go=false")
	if code != 0 || strings.Contains(out, "\x1b[") || !json.Valid([]byte(out)) {
		t.Fatalf("check --json: exit %d, %q %s", code, out, errOut)
	}
}
