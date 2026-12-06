package runner

import (
	"slices"
	"strings"
	"testing"
)

const exportMain = `package main

import (
	"fmt"
	"os"
	"slices"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "export" {
		fmt.Printf("export-args=%q\n", os.Args[2:])
		fmt.Fprintln(os.Stderr, "export-stderr")
		if slices.Contains(os.Args[2:], "--fail") {
			os.Exit(3)
		}
		return
	}
	fmt.Println("not export")
	os.Exit(9)
}
`

func TestExportIsAFletchCommand(t *testing.T) {
	if !slices.Contains(fletchCommands, "export") {
		t.Fatal("fletchCommands lacks export")
	}
	if !strings.Contains(commandUsage("export"), "fletch export") {
		t.Errorf("usage = %q", commandUsage("export"))
	}
}

func TestExportBuildsThenRunsApp(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": exportMain})
	stdout, stderr, code := runCLI(t, "export", "--json", "--serve", "out dir")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if want := `export-args=["--json" "--serve" "out dir"]` + "\n"; stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
	if !strings.Contains(stderr, "export-stderr") {
		t.Errorf("stderr lacks the app's output: %q", stderr)
	}
}

func TestExportPropagatesExitCode(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": exportMain})
	_, _, code := runCLI(t, "export", "--fail")
	if code != 3 {
		t.Fatalf("exit = %d, want 3", code)
	}
}

func TestExportBuildFailureSkipsApp(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": "package main\n\nfunc main() { undefined() }\n"})
	stdout, stderr, code := runCLI(t, "export")
	if code == 0 || stdout != "" {
		t.Fatalf("exit %d stdout %q", code, stdout)
	}
	if !strings.Contains(stderr, "go build failed") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestExportNoApp(t *testing.T) {
	t.Chdir(t.TempDir())
	_, stderr, code := runCLI(t, "export")
	if code != 1 || !strings.Contains(stderr, "fletch export:") {
		t.Fatalf("exit %d: %q", code, stderr)
	}
}
