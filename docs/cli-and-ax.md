# CLI and agent tools

## fletch dev

Runs the app behind a dev proxy (default `127.0.0.1:3000`, `--addr` to change):

- Watches `.go`, `.crest`, `go.mod`, `go.sum`, and `assets/` by polling; no CGO and no external watcher.
- `.go` or `.crest` change: `fletch gen`, `go build` of a new binary, start it on a fresh port, wait until it answers, swap the proxy to it, then stop the old process. Requests that arrive while no app is up wait for the next one instead of failing.
- CSS change: Tailwind rebuild and a `css` event; the browser swaps stylesheets without a reload.
- Build failure: every page shows an error overlay with the `.crest` or `.go` position (JSON for non-HTML clients). The next good build clears it.
- The app is started with `PORT` and `FLETCH_ADDR` set; it should listen there. Build tag `fletchdev` is set.
- Browsers connect to `/_fletch/dev` (server-sent events) through a script the proxy adds to HTML pages.
- A local socket serves the runtime tools (`logs`, `last_error`, and app-provided `live_state`, `query`, `jobs`) to `fletch mcp`; its address is in `.fletch/dev/ax.json`.

## fletch gen

Writes `_crest.go` (Crest), `_bind.go` (router binders), and Bob models when `bobgen.yaml` exists. Directories default to `./...`. With an `app/commands/` package it also writes `app/commands/commands_gen.go` (see App commands).

## fletch check --json

Prints diagnostics in one shape: `code`, `severity`, `file`, `line`, `col`, `message`, `hint`, `fix`. Exit code 1 when any has severity `error`.

| Range | Checks |
| --- | --- |
| W01xx | Routes: duplicate names, duplicate method and path, invalid patterns |
| W02xx | Auth: inputs without `Authorize` or `fletch.Public`, `Authorize` that only returns nil |
| W03xx | Templates and plugins, from the Crest compiler; `GO` for Go errors mapped to `.crest` positions; W0343 with `--cold-plugins` |
| W04xx | Assets: `asset("...")` naming a missing file |

## fletch db

`fletch db diff <name>` and `fletch db migrate`; see data-and-migrations.

## App commands

An app's binary has its own command line when `main` ends with `app.Main(ctx)` (or calls `app.RunCLI(ctx, os.Args[1:])`):

```go
func main() { app.New().Main(context.Background()) }
```

Built-in commands:

| Command | Does |
| --- | --- |
| `serve [--addr host:port]` | Serves HTTP and runs the job queue's workers (unless `fletch.WithoutQueueWorker`) until SIGINT or SIGTERM, then shuts down gracefully. Address: `--addr`, then `FLETCH_ADDR`, then `:$PORT`, then `:8080`. It is the default: no command, or a leading flag, runs `serve`, so `go run ./cmd/<name>` and `fletch dev` work unchanged. |
| `migrate [--dir db/migrations] [--dsn <dsn> [--driver sqlite]] [--status] [--dry-run]` | Applies pending `*.sql` migrations to the `fletch.WithDB` database, or to `--dsn` opened with a `database/sql` driver the app links. `--status` lists each as applied or pending; `--dry-run` lists what would run. Neither writes to the database. |
| `work` | Runs the job queue's workers without HTTP until SIGINT or SIGTERM, also when the web process uses `fletch.WithoutQueueWorker`. It refuses the in-process default queue, which another process cannot share. |
| `routes [--json]` | Lists the registered routes. |
| `help [command]` | Lists the commands, or one command's flags. |

Add commands with `fletch.WithCommands(...)` or `app.Command(...)`. A command is a `cli.Command` from `github.com/fletchhq/fletch/cli`, a standard-library-only module: a name, a summary, a usage line, a `Flags func(*flag.FlagSet)`, and `Run(ctx, *cli.Context) error`. Flags may come before or after positional arguments. `fletch.AppFrom(ctx)` returns the app and `fletch.DB(ctx)` its database. Return `cli.Exit(code)` to exit with a specific code; a bad command line exits 2 and any other error 1. A command named like a built-in replaces it.

Put commands in `app/commands/`: every exported `func X() cli.Command`, and every exported type with a `Command() cli.Command` method, is collected by `fletch gen` into `app/commands/commands_gen.go`, which provides `All() []cli.Command` and `Register(*fletch.App)`. The app passes `fletch.WithCommands(commands.All()...)`.

The fletch CLI runs them too. In an app directory, any command that is not a fletch command runs as an app command: `fletch seed-demo --reset`, `fletch serve`, `fletch migrate --status`. It builds the app into `.fletch/bin/app` when its sources changed and runs it with the terminal's stdin, stdout, and stderr, relays SIGINT and SIGTERM, and exits with its exit code. `fletch app <command> [args...]` (or `fletch run`) always runs the app, for a command that shares a name with a fletch command such as `dev`. `fletch help` lists the app's commands under "App commands", from `.fletch/bin/app --fletch-commands --json`, cached in `.fletch/bin/app.commands.json` until the binary is rebuilt. `fletch db migrate` is unchanged: it migrates a SQLite file without building the app.

## fletch ax

- `fletch ax inspect [subsystems|assets|images|elements|commands] --json`: the active providers, asset pipeline, image presets, Crest elements, and the app's commands. It builds the app (cached in `.fletch/bin/app`) and runs it with `--fletch-inspect`, which never starts the server, and reads elements from `.fletch/bin/compiler describe --json`.
- `fletch ax sync`: writes the `AGENTS.md` block, `CLAUDE.md` (once), `.agents/skills/*/SKILL.md`, `.mcp.json`, and `.fletch/docs.index.json`.

The app's `main` must end with `app.Main(ctx)` or `app.RunCLI(ctx, args)`, or call `app.HandleInspectFlag(os.Args[1:], os.Stdout)` before serving, so `--fletch-inspect` answers without starting the server.

## fletch state plan

`fletch state plan [dir] [--baseline <file>] [--json] [--fail-on-remount]` compares each Live component's state shape and template with `.fletch/state-manifest.json` and reports `resume`, `rerender`, or `remount`. `--write-manifest[=<file>]` records the baseline. See multi-node for deploy gating.

## fletch lsp

`fletch lsp [--gopls path] [--no-gopls] [--compiler path] [--log file]` is the Crest language server on stdio; `crest lsp` is the same server for standalone Crest, with specs from `crest.plugins.go`. It parses `.crest` files error-tolerantly, maps positions both ways between `.crest` and the generated `_crest.go` so gopls answers for Go expressions, and gives hover, completion, and diagnostics for plugin elements from their `ElementSpec`. With a `fletch.plugins.go` it reads specs from `.fletch/bin/compiler describe --json`. With `--no-gopls`, or no gopls on `PATH`, it still serves template diagnostics and element features.

## fletch island

Tier 3 islands are small Go packages under `islands/<name>` that TinyGo compiles to WebAssembly.

- `fletch island gen <package dir> <import path> <out file> <Type>...` writes a fixed-layout `live/wasm` codec for the named structs (fields of type `string`, `bool`, `int32`, `float64`, `[]string`), so the island and the server share them without `encoding/json`.
- `fletch island build [--dev] [--gc mode] [--cache volume] [-o dir] <name>` builds with the pinned TinyGo (`FLETCH_TINYGO`, `tinygo` on `PATH`, or the pinned Docker image) and reports the brotli size: W0502 above 100 KiB, W0503 (error) above 200 KiB.
- `fletch check` reports W0501 when an island imports `fmt`, `encoding/json`, `reflect`, `regexp`, `net/http`, or a template package, directly or through a package it imports.

## fletch inspect and fletch mcp

`fletch inspect <tool> --json [--args '{"key":"value"}']` runs one tool. `fletch mcp` serves the same tools over stdio MCP. Static tools (`app_info`, `routes`, `components`, `commands`, `schema`, `check`, `state_plan`, `docs_search`, `ax_inspect`) work from source; runtime tools need `fletch dev`, and say so in a structured error when it is not running.

## fletch docs

`fletch docs path` prints the docs directory of the Fletch version in `go.mod`. `fletch docs search "<query>" [--json]` searches them offline.
