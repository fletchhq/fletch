// Package runner is the Fletch CLI. The fletch.page/fletch and
// fletch.page/cmd/fletch commands both call Main.
package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"fletch.page"
	"fletch.page/ax"
	"fletch.page/cli"
	"fletch.page/elements/icon"
)

const usage = `usage:
  fletch new <name> [--dir <path>] [--module <path>] [--fletch-path <checkout>] [--single-config]
             [--js esbuild|importmap|vite] [--pm npm|pnpm|bun] [--template web|agent]
                                           write a runnable app (--single-config: one config/app.yaml;
                                           --js: the front end, default esbuild; --pm: what runs Vite;
                                           --template agent: add an AI assistant module)
  fletch upgrade [--dry-run] [--json] [--to <version>] [--fletch-path <checkout>] [--adopt] [--write-conflicts]
                                           3-way merge the app's scaffold files with this Fletch's templates
  fletch mod sync [--dir <app>] [--dry-run] [--json]
                                           replace every module of a local Fletch checkout in go.mod, then go mod tidy
  fletch build [-o <file>] [--os <goos>] [--arch <goarch>] [--ldflags <flags>] [--tags <tags>] [--skip-assets] [--json]
                                           generate, build assets, and compile the app with CGO_ENABLED=0
  fletch export [args...]                  build as fletch build does, then run the app binary with export [args...]
  fletch dev [--addr 127.0.0.1:3000] [--dashboard-addr 127.0.0.1:4000] [--no-dashboard] [--https] [--store-dir <dir>] [--tidy]
                                           run the app with rebuilds, CSS swap, an error overlay, and the
                                           dev dashboard on its own port (--tidy runs fletch mod sync first)
  fletch tls trust|untrust [--dry-run] [--json]
                                           trust (or remove) the local development CA in the OS trust store
  fletch tls status [--json]               the CA, its fingerprint and expiry, and whether it is trusted
  fletch tls cert <host> [host...] [--json]
                                           mint a leaf certificate under the local CA and print its paths
  fletch dns setup|teardown|status [--tld test] [--port 53535] [--dry-run] [--json]
                                           point *.test at loopback (resolver file on macOS, hosts block elsewhere)
  fletch link [name] [--app-addr host:port] [--dash-addr host:port] [--tld test]
                                           register this app for fletch proxy (https://<name>.test)
  fletch unlink [name]                     remove a linked app
  fletch sites [--json]                    list the linked apps
  fletch proxy [--http-addr 127.0.0.1:80] [--https-addr 127.0.0.1:443] [--dns-addr 127.0.0.1:53535] [--tld test]
                                           local HTTPS proxy and DNS for the linked apps
  fletch make module|handler|live|job|command|policy|migration|seeder|agent|tool|eval|mcp-server <name...> [--json] [--force]
                                           generate a module or one of its parts (fletch make for the list)
  fletch test [--evals] [--baseline <file>] [--tolerance 0.05] [--json] [packages and go test flags...]
                                           go test; --evals runs the //go:build eval tests, saves .fletch/evals/<time>.json,
                                           and fails on a failing case or a regression from the last run
  fletch gen [dir...]                      Crest templates, Nock schema_gen.go, router binders, and command wiring (dirs default to ./...)
  fletch gen openapi [--out openapi.json]  an OpenAPI 3.1 document from the routes and their input and output types
  fletch assets build [--src resources] [--out public/dist]
                                           fingerprint, minify, and compress the assets, and write the manifest
  fletch check [--json] [--cold-plugins] [--go=false]
                                           route, auth, template, asset, module, schema, and OpenAPI diagnostics
  fletch db generate [name] [--dialect sqlite|postgres] [--rename table.old:new] [--dry-run] [--json]
                                           diff modules/*/schema.go against the snapshot and write a migration
  fletch db migrate|rollback|status|fresh|seed [--dsn <url|file>] [--json]
                                           built-in migrator for SQLite and Postgres (DATABASE_URL, else storage/app.db)
  fletch inspect <tool> [--json] [--args '{...}']
                                           run one agent tool (fletch ax sync lists them)
  fletch inspect components --props [--json]
                                           every Crest component in source with its props
  fletch config show [--env <name>] [--json]
                                           every config value with its source; secrets are always masked
  fletch config check [--env <name>]       validate config YAML, interpolation, credentials, and the app's typed config
  fletch config env-example [--write]      a .env.example from config/*.go tags and config/**/*.yaml placeholders
  fletch credentials init [--env <name>]   create the master key and an encrypted credentials file
  fletch credentials edit [--env <name>] [--set key.path=value]... [--from-file <path>]
                                           change the encrypted credentials ($EDITOR, or non-interactively)
  fletch credentials show [--env <name>] [--redacted] [--get key.path]
                                           print the decrypted credentials
  fletch storage ls|stat|put|get|rm|sign ... [--disk <name>] [--json]
                                           browse and manage the configured storage disks (config/storage.yaml);
                                           fletch storage prints each subcommand's usage
  fletch ax inspect [section] [--json]     subsystems, assets, images, elements, config, storage, modules, schema, or openapi
  fletch ax sync [--agents=claude,cursor,codex,gemini,vscode,opencode]
                                           write AGENTS.md, skills, .mcp.json, the docs index, and each agent's MCP
                                           and rule files; the agents are remembered in .fletch/ax.json
  fletch ax init [--agents=...]            fletch ax sync that asks which agents to set up the first time
  fletch jobs list|stats|retry|cancel|pause|resume ...
                                           manage the job queue (an app command: run it in the app's root)
  fletch state plan [dir] [--baseline <file>] [--json] [--fail-on-remount] [--all] [--write-manifest[=<file>]]
                                           classify each Live component on deploy: resume, rerender, or remount
  fletch mcp                               serve the agent tools, docs (fletch-docs://), and skill prompts over stdio MCP
  fletch mcp inspect <url> | -- <command>  list an MCP server's tools, resources, and prompts, or call one
                                           (--call, --args, --read, --prompt, --json, --bearer-env)
  fletch lsp [--gopls path] [--no-gopls] [--compiler path] [--log file]
                                           Crest language server on stdio (wraps gopls)
  fletch island gen|build ...              generate island codecs or build a TinyGo island
  fletch docs [list] [--json]              list the doc topics of this Fletch version and of the
                                           fletch.page ecosystem modules in go.mod (as <module>/<topic>)
  fletch docs show <topic> [--json]        print one doc topic (a name from fletch docs list)
  fletch docs path                         the docs directory of this app's Fletch version
  fletch docs search <query> [--json]      search the docs of Fletch and of those modules
  fletch version                           print the Fletch version (also --version, -v)
  fletch app <command> [args...]           run the app's own command line (also: fletch run), even when a
                                           command shares a name with a fletch command
  fletch <app command> [args...]           any other command runs as an app command: serve, migrate, work, jobs,
                                           routes, and the commands in commands/
  fletch help                              this help, plus the app's commands when run in an app
  fletch <command> --help                  usage of one command`

// Main runs the fletch command with os.Args and exits with its status.
func Main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// newApp is the app the CLI reports when the working directory holds no
// app: the defaults plus the built-in elements.
func newApp() *fletch.App {
	return fletch.New(fletch.WithElements(icon.Element()))
}

func run(args []string, stdout, stderr io.Writer) int {
	ctx := context.Background()
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	if wantsHelp(args) {
		return commandHelp(args[0], stdout)
	}
	switch args[0] {
	case "version", "--version", "-v", "-version":
		fmt.Fprintf(stdout, "fletch %s\n", fletch.Version)
		return 0
	case "new":
		return newCmd(args[1:], stdout, stderr)
	case "upgrade":
		return upgradeCmd(ctx, args[1:], stdout, stderr)
	case "gen":
		return gen(ctx, args[1:], stdout, stderr)
	case "check":
		return checkCmd(ctx, args[1:], stdout, stderr)
	case "build":
		return buildCmd(ctx, args[1:], stdout, stderr)
	case "export":
		return exportCmd(ctx, args[1:], stdout, stderr)
	case "dev":
		return devCmd(ctx, args[1:], stdout, stderr)
	case "mod":
		return modCmd(ctx, args[1:], stdout, stderr)
	case "db":
		return dbCmd(ctx, args[1:], stdout, stderr)
	case "config":
		return configCmd(ctx, args[1:], stdout, stderr)
	case "credentials":
		return credentialsCmd(args[1:], stdout, stderr)
	case "storage":
		return storageCmd(ctx, args[1:], os.Stdin, stdout, stderr)
	case "make":
		return makeCmd(ctx, args[1:], stdout, stderr)
	case "test":
		return testCmd(ctx, args[1:], stdout, stderr)
	case "assets":
		return assetsCmd(ctx, args[1:], stdout, stderr)
	case "inspect":
		return inspectTool(ctx, args[1:], stdout, stderr)
	case "mcp":
		return mcpCmd(ctx, args[1:], os.Stdin, stdout, stderr)
	case "lsp":
		return lspCmd(ctx, args[1:], os.Stdin, stdout, stderr)
	case "docs":
		return docsCmd(ctx, args[1:], stdout, stderr)
	case "state":
		return stateCmd(ctx, args[1:], stdout, stderr)
	case "island":
		return islandCmd(ctx, args[1:], stdout, stderr)
	case "tls":
		return tlsCmd(ctx, args[1:], stdout, stderr)
	case "dns":
		return dnsCmd(args[1:], stdout, stderr)
	case "link":
		return linkCmd(args[1:], stdout, stderr)
	case "unlink":
		return unlinkCmd(args[1:], stdout, stderr)
	case "sites":
		return sitesCmd(args[1:], stdout, stderr)
	case "proxy":
		return proxyCmd(ctx, args[1:], stdout, stderr)
	case "app", "run":
		return appCmd(ctx, args[1:], stdout, stderr)
	case "help", "-h", "-help", "--help":
		return helpCmd(ctx, stdout, stderr)
	case "ax":
		if len(args) > 1 {
			switch args[1] {
			case "inspect":
				return runAxInspect(ctx, args[2:], stdout, stderr)
			case "sync":
				return axSync(ctx, args[2:], stdout, stderr)
			case "init":
				return axSyncWith(ctx, args[2:], true, os.Stdin, stdout, stderr)
			}
		}
	default:
		if !strings.HasPrefix(args[0], "-") {
			if code, ok := proxyApp(ctx, args, stdout, stderr); ok {
				return code
			}
		}
	}
	if slices.Contains(fletchCommands, args[0]) {
		fmt.Fprintln(stderr, commandUsage(args[0]))
		return 2
	}
	fmt.Fprintf(stderr, "fletch: unknown command %q\n%s\n", args[0], unknownHint)
	return 2
}

const unknownHint = "run 'fletch --help' to see available commands"

func isHelpFlag(a string) bool { return a == "-h" || a == "-help" || a == "--help" }

// wantsHelp reports whether args ask for the help of a fletch command, as
// in `fletch gen --help`.
func wantsHelp(args []string) bool {
	if len(args) < 2 || !slices.Contains(fletchCommands, args[0]) || slices.Contains([]string{"app", "run", "help"}, args[0]) {
		return false
	}
	for _, a := range args[1:] {
		if a == "--" {
			return false
		}
		if isHelpFlag(a) {
			return true
		}
	}
	return false
}

// commandUsage is the usage text of one command: every line of usage that
// starts a "fletch <name>" entry, with the lines that continue it.
func commandUsage(name string) string {
	var b strings.Builder
	b.WriteString("usage:\n")
	in := false
	for line := range strings.Lines(usage) {
		line = strings.TrimSuffix(line, "\n")
		if strings.HasPrefix(line, "  fletch ") {
			rest := strings.TrimPrefix(line, "  fletch ")
			in = rest == name || strings.HasPrefix(rest, name+" ")
		}
		if in {
			b.WriteString(line + "\n")
		}
	}
	if b.Len() == len("usage:\n") {
		return usage
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// commandHelp prints one command's usage to stdout and exits 0.
func commandHelp(name string, stdout io.Writer) int {
	fmt.Fprintln(stdout, commandUsage(name))
	return 0
}

var usageCommandRE = regexp.MustCompile(`^(  )(fletch (?:<app command>|[a-z]+(?: [a-z|]+)?))`)

// printUsage prints the usage text, with the commands highlighted on a
// color terminal.
func printUsage(w io.Writer) {
	st := cli.StyleFor(w)
	if !st.On {
		fmt.Fprintln(w, usage)
		return
	}
	for line := range strings.Lines(usage) {
		line = strings.TrimSuffix(line, "\n")
		if line == "usage:" {
			line = st.Bold(line)
		} else if m := usageCommandRE.FindStringSubmatchIndex(line); m != nil {
			line = line[:m[4]] + st.Cyan(line[m[4]:m[5]]) + line[m[5]:]
		} else if strings.HasPrefix(line, strings.Repeat(" ", 20)) {
			line = st.Dim(line)
		}
		fmt.Fprintln(w, line)
	}
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fl := flag.NewFlagSet(name, flag.ContinueOnError)
	fl.SetOutput(stderr)
	return fl
}

// interspersed moves flags in front of positional arguments, so
// `fletch docs search keyed list --json` parses. boolFlags take no value.
func interspersed(args []string, boolFlags ...string) []string {
	var flags, rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			rest = append(rest, a)
			continue
		}
		flags = append(flags, a)
		name := strings.TrimLeft(a, "-")
		if !strings.Contains(name, "=") && !slices.Contains(boolFlags, name) && i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return append(flags, rest...)
}

func writeValue(stdout, stderr io.Writer, v any) int {
	return write(stdout, stderr, func() ([]byte, error) {
		b, err := json.MarshalIndent(v, "", "  ")
		return append(b, '\n'), err
	})
}

func write(stdout, stderr io.Writer, render func() ([]byte, error)) int {
	b, err := render()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	stdout.Write(b)
	return 0
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

const pluginsFile = "fletch.plugins.go"

// gen writes app/commands/commands_gen.go, router binders, and the
// AppendJSON methods of //fletch:json types for the Go packages in dirs,
// compiles their
// templates, and runs Bob when bobgen.yaml exists. With a fletch.plugins.go
// in the working directory templates go through the app's own compiler,
// built into .fletch/bin and rebuilt only when its inputs change; without
// one they use the built-in elements.
func gen(ctx context.Context, dirs []string, stdout, stderr io.Writer) int {
	if len(dirs) > 0 && dirs[0] == "openapi" {
		return genOpenAPICmd(dirs[1:], stdout, stderr)
	}
	if len(dirs) == 0 {
		dirs = []string{"./..."}
	}
	if err := genCommands("."); err != nil {
		fmt.Fprintln(stderr, "fletch gen:", err)
		return 1
	}
	if err := genNock(".", stdout); err != nil {
		fmt.Fprintln(stderr, "fletch gen:", err)
		return 1
	}
	if err := genBinders(dirs); err != nil {
		fmt.Fprintln(stderr, "fletch gen:", err)
		return 1
	}
	if err := genJSONEncoders(dirs); err != nil {
		fmt.Fprintln(stderr, "fletch gen:", err)
		return 1
	}
	if code := genTemplates(ctx, dirs, stdout, stderr); code != 0 {
		return code
	}
	if err := genModels(ctx, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "fletch gen:", err)
		return 1
	}
	return 0
}

func genTemplates(ctx context.Context, dirs []string, stdout, stderr io.Writer) int {
	code, err := runCompiler(ctx, append([]string{"compile"}, dirs...), stdout, stderr, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "fletch gen:", err)
		return 1
	}
	return code
}

// ensureCompiler returns the path of .fletch/bin/compiler, building it when
// it is missing or its cache key (plugins file, the in-module packages it
// imports, go.mod, go.sum, Go version) has changed.
func ensureCompiler(ctx context.Context, stderr io.Writer) (string, error) {
	bin := filepath.Join(".fletch", "bin", "compiler")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	key, err := compilerKey(ctx)
	if err != nil {
		return "", err
	}
	keyFile := bin + ".key"
	if old, err := os.ReadFile(keyFile); err == nil && string(old) == key {
		if _, err := os.Stat(bin); err == nil {
			return bin, nil
		}
	}
	fmt.Fprintln(stderr, "fletch: building", bin)
	cmd := exec.CommandContext(ctx, "go", "build", "-tags", "fletchbuild", "-o", bin, "./"+pluginsFile)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		f := newGoBuildFailure(".", err, out.Bytes())
		f.What = "building " + bin
		return "", f
	}
	return bin, os.WriteFile(keyFile, []byte(key), 0o644)
}

func compilerKey(ctx context.Context) (string, error) {
	ver, err := exec.CommandContext(ctx, "go", "env", "GOVERSION").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOVERSION: %w", err)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00", strings.TrimSpace(string(ver)))
	for _, name := range []string{pluginsFile, "go.mod", "go.sum"} {
		b, err := os.ReadFile(name)
		if err != nil && !(name == "go.sum" && errors.Is(err, fs.ErrNotExist)) {
			return "", err
		}
		fmt.Fprintf(h, "%s:%d:%s\x00", name, len(b), b)
	}
	files, err := localSources()
	if err != nil {
		return "", err
	}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s:%d:%s\x00", filepath.ToSlash(name), len(b), b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// localSources lists, sorted, the .go files of every package in this module
// that fletch.plugins.go imports directly or transitively.
func localSources() ([]string, error) {
	mod, err := modulePath()
	if err != nil {
		return nil, err
	}
	bctx := build.Default
	bctx.CgoEnabled = false
	bctx.BuildTags = []string{"fletchbuild"}
	seen := map[string]bool{}
	var files []string
	queue := []string{pluginsFile}
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			return nil, err
		}
		for _, imp := range parsed.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return nil, err
			}
			rel, ok := strings.CutPrefix(path, mod)
			if !ok || (rel != "" && rel[0] != '/') {
				continue
			}
			dir := filepath.FromSlash(strings.TrimPrefix(rel, "/"))
			if dir == "" {
				dir = "."
			}
			if seen[dir] {
				continue
			}
			seen[dir] = true
			entries, err := os.ReadDir(dir)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
					continue
				}
				match, err := bctx.MatchFile(dir, e.Name())
				if err != nil {
					return nil, err
				}
				if !match {
					continue
				}
				name := filepath.Join(dir, e.Name())
				files = append(files, name)
				queue = append(queue, name)
			}
		}
	}
	slices.Sort(files)
	return files, nil
}

func modulePath() (string, error) {
	b, err := os.ReadFile("go.mod")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			mod := strings.TrimSpace(rest)
			if i := strings.Index(mod, "//"); i >= 0 {
				mod = strings.TrimSpace(mod[:i])
			}
			if u, err := strconv.Unquote(mod); err == nil {
				mod = u
			}
			return mod, nil
		}
	}
	return "", errors.New("go.mod has no module directive")
}

func printDisks(w io.Writer, def string, disks []ax.DiskInspect) {
	for _, d := range disks {
		mark := " "
		if d.Name == def {
			mark = "*"
		}
		if d.Error != "" {
			fmt.Fprintf(w, "  %s %-12s ERROR %s\n", mark, d.Name, d.Error)
			continue
		}
		fmt.Fprintf(w, "  %s %-12s %-16s %s\n", mark, d.Name, d.Provider, strings.Join(d.Capabilities, ","))
		for _, k := range sortedKeys(d.Settings) {
			fmt.Fprintf(w, "      %s=%s\n", k, d.Settings[k])
		}
	}
}

func printStorage(w io.Writer, s ax.StorageInspect) {
	fmt.Fprintf(w, "storage from %s, default disk %s\n\n", s.Source, s.Default)
	printDisks(w, s.Default, s.Disks)
}
