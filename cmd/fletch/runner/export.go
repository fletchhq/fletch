package runner

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
)

// exportCmd is fletch export [args...]: build the app as fletch build does,
// then run the binary with export and args. Build progress goes to stderr so
// stdout carries only what the app's export command prints, and the app's
// exit code is returned as is.
func exportCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	src, pkg, err := detectApp()
	if err == nil && src == noApp {
		err = errNoApp
	}
	if err != nil {
		fmt.Fprintln(stderr, "fletch export:", err)
		return 1
	}
	bin := filepath.Join("bin", appBinaryName(pkg))
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if code := buildCmd(ctx, []string{"-o", bin}, stderr, stderr); code != 0 {
		return code
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		fmt.Fprintln(stderr, "fletch export:", err)
		return 1
	}
	return execApp(abs, append([]string{"export"}, args...), stdout, stderr)
}
