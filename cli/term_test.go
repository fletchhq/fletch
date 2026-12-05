package cli_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/cli"
)

func TestLocalURL(t *testing.T) {
	for _, tc := range []struct {
		addr, want string
		wildcard   bool
	}{
		{":8080", "http://localhost:8080", true},
		{"0.0.0.0:8080", "http://localhost:8080", true},
		{"[::]:8080", "http://localhost:8080", true},
		{"127.0.0.1:8080", "http://localhost:8080", false},
		{"[::1]:3000", "http://localhost:3000", false},
		{"localhost:3000", "http://localhost:3000", false},
		{"192.168.1.20:8080", "http://192.168.1.20:8080", false},
		{"[fe80::1]:8080", "http://[fe80::1]:8080", false},
	} {
		got, wildcard := cli.LocalURL(tc.addr)
		if got != tc.want || wildcard != tc.wildcard {
			t.Errorf("LocalURL(%q) = %q, %v; want %q, %v", tc.addr, got, wildcard, tc.want, tc.wildcard)
		}
	}
}

func TestNetworkURL(t *testing.T) {
	addrs := func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
			&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)},
			&net.IPNet{IP: net.ParseIP("169.254.3.4"), Mask: net.CIDRMask(16, 32)},
			&net.IPNet{IP: net.ParseIP("192.168.1.20"), Mask: net.CIDRMask(24, 32)},
		}, nil
	}
	if got := cli.NetworkURL("0.0.0.0:8080", addrs); got != "http://192.168.1.20:8080" {
		t.Errorf("NetworkURL = %q", got)
	}
	none := func() ([]net.Addr, error) { return nil, errors.New("no interfaces") }
	if got := cli.NetworkURL(":8080", none); got != "" {
		t.Errorf("NetworkURL without interfaces = %q, want empty", got)
	}
}

func TestColorEnabled(t *testing.T) {
	var buf bytes.Buffer
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	if cli.ColorEnabled(&buf) {
		t.Error("a buffer is not a terminal, but ColorEnabled is true")
	}
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if cli.ColorEnabled(f) {
		t.Error("a regular file is not a terminal, but ColorEnabled is true")
	}
	t.Setenv("CLICOLOR_FORCE", "1")
	if !cli.ColorEnabled(&buf) {
		t.Error("CLICOLOR_FORCE=1 should force color")
	}
	t.Setenv("NO_COLOR", "1")
	if cli.ColorEnabled(&buf) {
		t.Error("NO_COLOR must win over CLICOLOR_FORCE")
	}
}

func TestStyleOffIsPlain(t *testing.T) {
	st := cli.Style{}
	if got := st.Bold("x") + st.Status(500) + st.Cyan("y"); got != "x500y" {
		t.Errorf("off style = %q", got)
	}
	on := cli.Style{On: true}
	for code, want := range map[int]string{200: "\x1b[32m", 302: "\x1b[36m", 404: "\x1b[33m", 503: "\x1b[31m"} {
		if got := on.Status(code); !strings.HasPrefix(got, want) {
			t.Errorf("Status(%d) = %q, want prefix %q", code, got, want)
		}
	}
}

func TestTableAlignsStyledCells(t *testing.T) {
	var buf bytes.Buffer
	st := cli.Style{On: true}
	cli.Table(&buf, st, "", []string{"METHOD", "PATH"}, [][]string{
		{st.Green("GET"), "/"},
		{st.Yellow("DELETE"), "/items/{id}"},
	})
	lines := strings.Split(strings.TrimSuffix(cli.StripANSI(buf.String()), "\n"), "\n")
	want := []string{"METHOD  PATH", "GET     /", "DELETE  /items/{id}"}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("table =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestHelpIsPlainWithoutATerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	var out bytes.Buffer
	r := &cli.Runner{Program: "app", Default: "serve", Stdout: &out}
	r.Add(cli.Command{Name: "serve", BuiltIn: true, Summary: "Serve", Run: func(context.Context, *cli.Context) error { return nil }})
	if err := r.Run(context.Background(), []string{"help"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "\x1b[") {
		t.Errorf("help to a buffer has ANSI escapes: %q", out.String())
	}
	out.Reset()
	t.Setenv("CLICOLOR_FORCE", "1")
	_ = r.Run(context.Background(), []string{"help"})
	if !strings.Contains(out.String(), "\x1b[36mserve\x1b[0m") {
		t.Errorf("forced color help lacks a styled command name: %q", out.String())
	}
	t.Setenv("NO_COLOR", "1")
	out.Reset()
	_ = r.Run(context.Background(), []string{"help"})
	if strings.Contains(out.String(), "\x1b[") {
		t.Errorf("NO_COLOR help has ANSI escapes: %q", out.String())
	}
}

func TestListenFreeSkipsABusyPort(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	ln, err := cli.ListenFree(busy.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if ln.Addr().String() == busy.Addr().String() {
		t.Fatalf("ListenFree returned the busy address %s", busy.Addr())
	}
}
