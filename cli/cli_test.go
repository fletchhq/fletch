package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cli"
)

type got struct {
	name  string
	args  []string
	reset bool
	count int
	wait  time.Duration
	in    string
}

func newRunner(t *testing.T, g *got) (*cli.Runner, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, errOut bytes.Buffer
	r := &cli.Runner{Program: "demo", Default: "serve", Stdin: strings.NewReader("piped"), Stdout: &out, Stderr: &errOut}
	r.Add(cli.Command{
		Name: "serve", Summary: "Serve HTTP", BuiltIn: true,
		Flags: func(fs *flag.FlagSet) { fs.String("addr", ":8080", "listen address") },
		Run: func(ctx context.Context, c *cli.Context) error {
			g.name, g.args = c.Name+" "+c.String("addr"), c.Args
			return nil
		},
	}, cli.Command{
		Name: "seed-demo", Summary: "Seed demo rows", Usage: "seed-demo [--reset] [--count n] <label>",
		Flags: func(fs *flag.FlagSet) {
			fs.Bool("reset", false, "drop rows first")
			fs.Int("count", 10, "rows to add")
			fs.Duration("wait", time.Second, "pause")
		},
		Run: func(ctx context.Context, c *cli.Context) error {
			g.name, g.args, g.reset, g.count, g.wait = c.Name, c.Args, c.Bool("reset"), c.Int("count"), c.Duration("wait")
			b := make([]byte, 5)
			n, _ := c.Stdin.Read(b)
			g.in = string(b[:n])
			if c.Arg(0) == "fail" {
				return cli.Exit(7)
			}
			return nil
		},
	}, cli.Command{
		Name: "secret", Hidden: true,
		Run: func(ctx context.Context, c *cli.Context) error { g.name = "secret"; return nil },
	})
	return r, &out, &errOut
}

func TestRunDispatchesWithInterspersedFlags(t *testing.T) {
	var g got
	r, _, _ := newRunner(t, &g)
	if err := r.Run(context.Background(), []string{"seed-demo", "first", "--reset", "--count", "3", "second", "--", "--literal"}); err != nil {
		t.Fatal(err)
	}
	if g.name != "seed-demo" || !g.reset || g.count != 3 || g.wait != time.Second || g.in != "piped" {
		t.Fatalf("got %+v", g)
	}
	if strings.Join(g.args, ",") != "first,second,--literal" {
		t.Fatalf("args = %q", g.args)
	}
}

func TestRunDefaultsWhenNoCommandOrLeadingFlag(t *testing.T) {
	for _, args := range [][]string{nil, {"--addr", ":9000"}} {
		var g got
		r, _, _ := newRunner(t, &g)
		if err := r.Run(context.Background(), args); err != nil {
			t.Fatal(err)
		}
		want := "serve :8080"
		if len(args) > 0 {
			want = "serve :9000"
		}
		if g.name != want {
			t.Errorf("args %q ran %q, want %q", args, g.name, want)
		}
	}
}

func TestHelpListsVisibleCommands(t *testing.T) {
	r, out, _ := newRunner(t, &got{})
	if err := r.Run(context.Background(), []string{"--help"}); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"Built-in commands:", "serve (default)", "Commands:", "seed-demo", "Seed demo rows"} {
		if !strings.Contains(s, want) {
			t.Errorf("help lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "secret") {
		t.Errorf("help shows a hidden command:\n%s", s)
	}
	out.Reset()
	if err := r.Run(context.Background(), []string{"help", "seed-demo"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "usage: demo seed-demo [--reset] [--count n] <label>") || !strings.Contains(out.String(), "-count") {
		t.Errorf("command help:\n%s", out)
	}
}

func TestManifestDescribesEveryCommand(t *testing.T) {
	r, out, _ := newRunner(t, &got{})
	if err := r.Run(context.Background(), []string{cli.ManifestFlag, "--json"}); err != nil {
		t.Fatal(err)
	}
	var m cli.Manifest
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if m.Program != "demo" || m.Default != "serve" || len(m.Commands) != 3 {
		t.Fatalf("manifest = %+v", m)
	}
	seed := m.Commands[1]
	if seed.Name != "seed-demo" || seed.BuiltIn || seed.Usage != "seed-demo [--reset] [--count n] <label>" {
		t.Fatalf("seed-demo spec = %+v", seed)
	}
	types := map[string]string{}
	for _, f := range seed.Flags {
		types[f.Name] = f.Type + "=" + f.Default
	}
	if types["reset"] != "bool=false" || types["count"] != "int=10" || types["wait"] != "duration=1s" {
		t.Fatalf("flags = %v", types)
	}
	if !m.Commands[0].BuiltIn || !m.Commands[2].Hidden || m.Commands[2].Usage != "secret" {
		t.Fatalf("serve/secret specs = %+v %+v", m.Commands[0], m.Commands[2])
	}
}

func TestErrorsAndExitCodes(t *testing.T) {
	r, _, errOut := newRunner(t, &got{})
	err := r.Run(context.Background(), []string{"nope"})
	if !errors.Is(err, cli.ErrUsage) || cli.ExitCode(err) != 2 || !strings.Contains(errOut.String(), `unknown command "nope"`) {
		t.Fatalf("unknown: %v %q", err, errOut)
	}
	err = r.Run(context.Background(), []string{"seed-demo", "--count", "x"})
	if cli.ExitCode(err) != 2 {
		t.Fatalf("bad flag: %v", err)
	}
	if code := r.Main(context.Background(), []string{"seed-demo", "fail"}); code != 7 {
		t.Fatalf("Exit(7): code %d", code)
	}
	errOut.Reset()
	r.Add(cli.Command{Name: "boom", Run: func(context.Context, *cli.Context) error { return errors.New("kaput") }})
	if code := r.Main(context.Background(), []string{"boom"}); code != 1 || !strings.Contains(errOut.String(), "demo: kaput") {
		t.Fatalf("boom: code %d %q", code, errOut)
	}
	if cli.ExitCode(nil) != 0 {
		t.Fatal("nil error is not exit 0")
	}
}

func TestAddReplacesAndValidates(t *testing.T) {
	var g got
	r, _, _ := newRunner(t, &g)
	r.Add(cli.Command{Name: "serve", Run: func(context.Context, *cli.Context) error { g.name = "mine"; return nil }})
	if err := r.Run(context.Background(), nil); err != nil || g.name != "mine" {
		t.Fatalf("replaced serve: %v %q", err, g.name)
	}
	if len(r.Commands()) != 3 {
		t.Fatalf("replace appended: %d commands", len(r.Commands()))
	}
	for _, c := range []cli.Command{{Name: "help", Run: func(context.Context, *cli.Context) error { return nil }}, {Name: "Bad"}, {Name: "ok"}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Add(%q) did not panic", c.Name)
				}
			}()
			r.Add(c)
		}()
	}
}

func TestContextAccessorsPanicOnUnknownFlag(t *testing.T) {
	c := &cli.Context{Name: "x", Flags: flag.NewFlagSet("x", flag.ContinueOnError)}
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), `no flag "missing"`) {
			t.Fatalf("recover = %v", r)
		}
	}()
	c.String("missing")
}
