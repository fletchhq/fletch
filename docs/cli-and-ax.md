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

Writes `_crest.go` (Crest), `_bind.go` (router binders), and Bob models when `bobgen.yaml` exists. Directories default to `./...`.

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

## fletch ax

- `fletch ax inspect [subsystems|assets|images|elements] --json`: the active providers, asset pipeline, image presets, and Crest elements. It builds the app (cached in `.fletch/bin/app`) and runs it with `--fletch-inspect`, which never starts the server, and reads elements from `.fletch/bin/compiler describe --json`.
- `fletch ax sync`: writes the `AGENTS.md` block, `CLAUDE.md` (once), `.agents/skills/*/SKILL.md`, `.mcp.json`, and `.fletch/docs.index.json`.

The app's `main` must call `app.HandleInspectFlag(os.Args[1:], os.Stdout)` before serving, so `--fletch-inspect` answers without starting the server.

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

`fletch inspect <tool> --json [--args '{"key":"value"}']` runs one tool. `fletch mcp` serves the same tools over stdio MCP. Static tools (`app_info`, `routes`, `components`, `schema`, `check`, `state_plan`, `docs_search`, `ax_inspect`) work from source; runtime tools need `fletch dev`, and say so in a structured error when it is not running.

## fletch docs

`fletch docs path` prints the docs directory of the Fletch version in `go.mod`. `fletch docs search "<query>" [--json]` searches them offline.
