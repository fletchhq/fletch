# CLI and agent tools

`fletch --help` lists every command and `fletch <command> --help` (or `-h`) prints one command's usage; both exit 0 and write to stdout. `fletch version` (also `--version`, `-v`) prints the version. A mistyped command prints `fletch: unknown command "<name>"` and a hint, and exits 2.

## fletch new

`fletch new <name|path> [--dir <path>] [--module <path>] [--fletch-path <checkout>] [--single-config]` writes a runnable modular monolith (see [modules.md](modules.md)). A path such as `./shop` or `/tmp/shop` names the app after its last element and creates it there; use `--dir` when that element is not a valid name. The scaffold includes `AGENTS.md`, skills, and `.mcp.json` (what `fletch ax sync` writes), so agents can work in it at once. It prints the next step (`cd <dir> && go mod tidy && fletch dev`); `go test ./...` runs the tests.

`fletch new <name> --site` writes a static marketing or docs site instead; see [Static site scaffolding](#static-site-scaffolding).

## fletch build

`fletch build [-o <file>] [--os <goos>] [--arch <goarch>] [--ldflags <flags>] [--tags <tags>] [--skip-assets] [--json]` runs `fletch gen`, builds `resources/` into `public/dist` (`fletch assets build`), and compiles the app with `CGO_ENABLED=0` into one binary, `bin/<app name>` by default. `--os` and `--arch` cross-compile. `--json` prints the binary path, size, duration, and what ran.

## fletch make

`fletch make module|handler|live|job|command|policy|migration|seeder|email|auth|resource|admin-page <name...> [--json] [--force]` generates a module or one of its parts and registers it. `make handler` takes `--method` and `--path`. The output lists the files created, the existing files it updated (such as `routes.go`), and the next steps; with `--json` a failure is `{"error":{"code","message","hint"}}`. `make email <name>` writes `ui/emails/<name>.{go,crest}` plus a table-based `ui/emails/layout.{go,crest}` the first time, and compiles them. See [modules.md](modules.md).

- `fletch make resource <Name> [--module m] [--table t] [--panel p] [--json]` reads the module's Nock schema and scaffolds `modules/<m>/admin_<table>.go`, `modules/<m>/admin_<table>_test.go`, `AdminResources()` in `modules/<m>/admin.go`, and `bootstrap/admin.go` on first use. It adds `fletch.page/sight` and `fletch.page/auth/rbac` to `go.mod`; run `go mod tidy`, then `fletch ax sync` for Sight's skill. `fletch make sight <Name>` and `fletch make admin <Name>` are the same command. See `fletch docs show sight/sight`.
- `fletch make auth [--social] [--passkeys] [--json] [--force]` writes `modules/auth/` (register, login with `LoginThrottle` and remember-me rotation, email verification, password reset, magic links, TOTP two-factor with recovery codes, active sessions, and with the flags `oauth.Registry` social sign-in and WebAuthn passkeys), Crest views, `ui/emails/` templates, a `create_auth` migration, and mounts the module. It refuses an existing `modules/auth` without `--force`. See [authentication.md](authentication.md).
- `fletch make admin-page <Name> [--module m] [--panel p] [--record <resource>] [--json]` scaffolds a custom Sight `CustomPage`, or a per-record `RecordPage` on `<resource>` with `--record` (also `fletch make sight-page`). See `fletch docs show sight/sight`.

## fletch dev

Runs the app behind a dev proxy (default `127.0.0.1:3000`, `--addr` to change):

- Watches `.go`, `.crest`, `go.mod`, `go.sum`, `assets/`, and `content/` by polling; no CGO and no external watcher.
- `content/` change (Markdown and other content files): a `reload` event and no rebuild. Under `fletch dev` (`FLETCH_DEV=1`) a Static content collection reads `content/` from disk and picks up the edit itself.
- `.go` or `.crest` change: `fletch gen`, `go build` of a new binary, start it on a fresh port, wait until it answers, swap the proxy to it, then stop the old process. Requests that arrive while no app is up wait for the next one instead of failing.
- CSS change: Tailwind rebuild and a `css` event; the browser swaps stylesheets without a reload.
- Build failure: every page shows an error overlay with the `.crest` or `.go` position (JSON for non-HTML clients). The next good build clears it.
- The app is started with `PORT` and `FLETCH_ADDR` set; it should listen there. Build tag `fletchdev` is set.
- Browsers connect to `/_fletch/dev` (server-sent events) through a script the proxy adds to HTML pages.
- A local socket serves the runtime tools (`logs`, `last_error`, and app-provided `live_state`, `query`, `jobs`) to `fletch mcp`; its address is in `.fletch/dev/ax.json`.
- `--https` serves the dev proxy over TLS at `https://<app>.localhost:<port>` (see Local HTTPS and DNS below).
- The dev dashboard (see below) gets its own stable port, `127.0.0.1` on the `--addr` port plus 1000 (`4000` by default), or `--dashboard-addr`; `--no-dashboard` turns it off. fletch dev forwards that port to the dashboard of whichever build is current, so its URL survives rebuilds and nothing binds twice. Each build gets `FLETCH_DASHBOARD_ADDR` (a private port), `FLETCH_DEV_PROXY` (the proxy's URL, used for links), or `FLETCH_NO_DASHBOARD=1`.
- After the first build it prints a banner with the app's name (the module's last path element), the app URL, the dashboard URL, the time to ready in ms, and the app's routes, database, jobs, mail, Live pages, and assets, read from the running build. The build's own time is logged before it as `built in N ms`. The app itself prints no banner under fletch dev, only its request log, prefixed `app[n]`.

- A `go.mod` or `go.sum` that is out of sync (`missing go.sum entry`, `updates to go.mod needed`, `no required module provides package`) is shown once, with the raw `go build` output and a hint, in the terminal and in the overlay. When `go.mod` replaces `fletch.page` with a local checkout that has modules `go.mod` does not replace yet, the hint names them. `fletch check` and every command that builds the app give the same hint.
- `--tidy` runs `fletch mod sync` before the first build.

## Go workspaces

If a build reports a missing workspace member, run `go env GOMOD GOWORK` in the app. Go can discover an ancestor `go.work` or use one named by `GOWORK`. A sibling checkout alone changes nothing. To include the app deliberately, run `go work use ./path/to/app` from the workspace root. Fletch reports membership errors without editing the workspace.

A workspace can also hide stale requirements by selecting local code. Check a standalone release after the initial tidy:

```sh
GOWORK=off CGO_ENABLED=0 go mod tidy -diff
GOWORK=off CGO_ENABLED=0 go test ./...
GOWORK=off CGO_ENABLED=0 go build ./...
```

`GOWORK=off` ignores workspace overrides, not the app's own `replace` directives. Remove local replacements before checking published versions. Dependencies' replacements don't carry over.

Separate Go modules let a router user avoid pulling in the whole framework and its adapters. The tradeoff is independent versions: replacing `fletch.page` doesn't replace `fletch.page/router`. For local development, use `fletch new demo --fletch-path ../fletch` or review `fletch mod sync --dry-run` after adding a root replacement. Inside the framework checkout, keep its workspace active and test each changed module. A root `go test ./...` stops at nested `go.mod` files.

## fletch mod sync

`fletch mod sync [--dir <app>] [--dry-run] [--json]` makes `go.mod` and `go.sum` match a local Fletch checkout. When `go.mod` has `replace fletch.page => <path>`, it adds or updates a `replace` for every module under `<path>` (not `examples/`, `bench/`, `testdata/`, or dot directories), with relative paths when the root replace is relative, then runs `go mod tidy`. With no local replace it runs `go mod tidy`. `--dry-run` prints the replaces and writes nothing. `fletch upgrade` does the same replace step for an app with a local checkout (and only plans it under `--dry-run`).

## fletch upgrade

`fletch upgrade [--dry-run] [--json] [--to <version>] [--fletch-path <checkout>] [--no-tidy] [--skip-gen] [--skip-ax] [--skip-check] [--write-conflicts] [--adopt]` brings an app's scaffold files up to the templates of this Fletch.

`fletch new` records each file it writes, with its content, in `.fletch/scaffold.json`. `fletch upgrade` compares three versions of each file: that recorded base, the file on disk, and the new template.

- Unedited since `fletch new`: replaced with the new template (Updated).
- Edited, template unchanged: left alone (Kept).
- Edited, template changed: a pure-Go 3-way merge. A clean merge is written (Merged); a conflict leaves the file untouched and writes the new version and a patch under `.fletch/upgrade-conflicts/` (Could not auto-apply). `--write-conflicts` writes conflict markers into the file instead.
- New in the template: written (Added). Deleted locally, or present but never recorded: reported (Needs review), never restored or overwritten.
- Generated files are rebuilt with `fletch gen` and `fletch ax sync` (Regenerated), then `fletch check` runs. Fletch-managed skills count as generated: they are rewritten in place, and the ones this Fletch no longer ships are pruned (Removed). `--dry-run` lists the skills it would rewrite or prune.
- A file the template no longer has is left on disk and no longer tracked. An app made before shared UI moved under `ui/` keeps its top-level `layouts/` and `ui/badge.*`, gains `ui/layouts/`, `ui/components/`, and `ui/partials/`, and can move its own code over when it likes; `fletch make module` imports `layouts/` while `ui/layouts/` does not exist.

`--to` sets the requirements of `fletch.page` and its submodules in `go.mod` (not ecosystem modules such as `fletch.page/sight`), `--fletch-path` points its local replaces at a checkout. `--dry-run` prints the plan and diffs and writes nothing. `--adopt` starts tracking an app made before `.fletch/scaffold.json` existed. The exit code is 1 when a file could not merge or the check failed. `--json` prints the whole report as JSON.

Fletch moved from `github.com/fletchhq/fletch` to `fletch.page` in v0.5.0. On an app that still requires the old path, `fletch upgrade` and `fletch mod sync` stop with an error that says so: rewrite `github.com/fletchhq/fletch` to `fletch.page` in `go.mod` and in every import first. `fletch docs` and `fletch ax sync` still read its docs and skills, but `fletch gen` (and so `fletch dev` and `fletch build`) writes `fletch.page` imports; until the app moves, use the CLI of its version: `go install github.com/fletchhq/fletch/cmd/fletch@v0.4.0`.

## Terminal output

Every command writes plain text when its output is not a terminal, so pipes, files, and CI logs never get ANSI escapes. On a terminal, headings, command names, statuses, and URLs are styled. `NO_COLOR` set to any value turns styling off everywhere; `CLICOLOR_FORCE` set to anything but `0` turns it on for a pipe (fletch dev sets it for the app when its own terminal has color). `--json` output is always pure JSON: no styling, no banner.

Addresses are printed as URLs a terminal can open: `:8080`, `0.0.0.0:8080`, and `127.0.0.1:8080` all print `http://localhost:8080`. An app listening on every interface also prints its `Network:` URL on the machine's first LAN address.

`serve` starts with a banner:

```
  fletch 0.1.0  shop  dev  ready in 38 ms

  ➜ App:        http://localhost:8080
  ➜ Network:    http://192.168.1.20:8080
  ➜ Dashboard:  http://localhost:9080

  routes    12
  database  sqlite
  jobs      quiver.sqlite · 3 handlers · 1 schedule · workers on
  mail      mail.outbox · dev inbox (nothing is delivered)
  live      2 pages · pubsub.memory
  assets    tailwind
```

`ready in` counts from process start. In dev mode each request is logged with its time, method, path, status (2xx green, 3xx cyan, 4xx yellow, 5xx red), and duration.

## Dev dashboard

In dev mode (`fletch dev`, `serve --dev`, or `FLETCH_DEV=1`) the app serves a dashboard on its own loopback port: `127.0.0.1` on the app's port plus 1000, or `--dashboard-addr` / `FLETCH_DASHBOARD_ADDR` / `fletch.WithDevDashboard(fletch.DevDashboard{Addr: ...})`, in that order. A busy port moves it to the next free one, so it never stops the app; the banner shows where it landed. It listens on loopback only, answers only `localhost` and loopback `Host` headers, and, since v1.3, can run SQL, run commands, and manage jobs and mail, so every change needs a per-process CSRF token (see [dev-dashboard.md](dev-dashboard.md)). It never runs in production mode; `--no-dashboard`, `FLETCH_NO_DASHBOARD=1`, or `DevDashboard{Disabled: true}` turn it off in dev mode too.

The page is embedded in the binary: no CDN, no Node, light and dark themes from `prefers-color-scheme`. Each panel reads a JSON endpoint and updates live over server-sent events from `/api/events` (`request` per request, `mail` when the outbox changes).

| Panel | Endpoint | Shows |
| --- | --- | --- |
| Overview | `/api/overview` | App, Fletch and Go versions, uptime, app URL, goroutines, memory, route and command counts, database, and every subsystem's provider (as in `fletch ax inspect`) |
| Routes | `/api/routes` | Every route and mount with method, name, kind, and handler; GET routes without parameters link to the app; searchable |
| Requests | `/api/requests` | The last 200 requests: time, method, path, status, duration, size, error |
| Jobs | `/api/jobs` | The queue provider and settings, its job handlers and schedules (queues that implement `quiver.Inspector`, which every built-in queue does), and pending, delayed, and dead counts for managed queues, each queue's counts and paused state, and the Pause, Resume, Retry, Cancel, Delete, Purge, and Run now actions |
| Mail | `/api/mail` | With the default `mail.Outbox` mailer, every message sent, with headers, text, and HTML in a sandboxed frame |
| Commands | `/api/commands` | The app's commands with usage, summaries, and flags |
| Storage | `/api/storage/disks`, `/api/storage/objects` | Every storage disk and its objects: browse, preview, upload, sign, delete (see [storage.md](storage.md)) |
| Config | `/api/config` | The app's configuration report, read-only, with secrets masked: environment, files, and each value's source and env var |

The v1.3 dashboard adds a database explorer, an interactive command runner, job management, a full mail inspector, logs, and `fletch.Dump` output; [dev-dashboard.md](dev-dashboard.md) covers them. `/api/panels` lists the panels. Add one with `fletch.WithDevDashboard(fletch.DevDashboard{Panels: []fletch.DevPanel{{ID: "flags", Title: "Feature flags", Data: func(r *http.Request) (any, error) { ... }}}})`: its data is served at `/api/<ID>` and shown as a table when it is a list of objects, as JSON otherwise.

## Local HTTPS and DNS

Browsers want HTTPS for secure cookies, service workers, and most new platform APIs. Fletch runs a pure-Go local certificate authority (ECDSA P-256) and two ways to use it; [dev-dashboard.md](dev-dashboard.md) explains when to pick which. All commands below take `--json`, and none needs Node, CGO, or a third-party tool.

Everything lives in one store directory: `--store-dir`, else `$FLETCH_TLS_DIR`, else `$FLETCH_HOME`, else `~/.fletch`. It holds `ca/rootCA.pem` and its key, `certs/` (leaf certificates, one PEM each with the key), and `sites.json`.

### fletch dev --https

`fletch dev --https [--store-dir <dir>]` terminates TLS on the dev proxy with a leaf for `<app>.localhost`, `*.<app>.localhost`, `localhost`, `127.0.0.1`, and `::1`, minted on first use. `<app>` is the working directory's name as one DNS label (`Shop_App` becomes `shop-app`). The banner shows `App: https://shop-app.localhost:3000` and the dashboard stays on plain `http://localhost:4000`. The app itself still speaks HTTP to the proxy; it gets `FLETCH_DEV_PROXY` set to the HTTPS URL, and `FLETCH_HTTPS=0` so it does not also wrap itself in TLS. The proxy advertises HTTP/1.1 only, so Live WebSockets work. When the CA is not in the OS trust store, the banner says so.

`*.localhost` resolves to loopback in browsers and most systems without any DNS setup. The app's own `serve --dev --https` does the same without the dev proxy.

### fletch tls

| Command | Does |
| --- | --- |
| `fletch tls trust [--dry-run]` | Creates the CA if needed and installs it in the OS trust store: `/Library/Keychains/System.keychain` with admin trust settings on macOS (`sudo security add-trusted-cert -d`, asks for your password; Chrome and other Chromium browsers ignore a CA in the login keychain), `/usr/local/share/ca-certificates` or `/etc/pki/ca-trust/source/anchors` on Linux (with `sudo`), and the current user's Root store on Windows (`certutil -user`). `--dry-run` prints the exact commands and changes nothing; without a CA it names the file the CA would be written to and does not create it. Restart open browsers afterwards. |
| `fletch tls untrust [--dry-run]` | Removes the CA from the trust store. On macOS it first reads which keychains hold this CA (by SHA-1) and whether it has admin trust settings, then removes only those: the admin trust settings and the `System.keychain` copy with `sudo`, and any copy an older Fletch left in the login keychain. With no CA, or a CA in no keychain, it does nothing. A read that fails for any reason other than "not found" (an unreadable keychain, for one) stops it with an error rather than an empty plan. `--dry-run` runs only those reads. The files in the store directory stay. |
| `fletch tls status [--json]` | Whether the CA exists, its path, SHA-1 fingerprint (the hash `security -Z` uses) and expiry, and whether the trust store has it. On macOS it is trusted only when the CA is in `/Library/Keychains/System.keychain` with admin trust settings for that exact certificate, matched by SHA-1 in `security trust-settings-export -d` (read without `sudo`, through a temp file), that trust it as a root for SSL: an unconditional trustRoot, or an SSL or unconstrained trustRoot/trustAsRoot setting with no key-usage limit that excludes signing certificates and no application or host-name scope, with no SSL deny. Trust settings that belong to another certificate with the same name do not count, and malformed ones show as untrusted. A keychain or trust store that cannot be read is an error, not "untrusted". A CA left in the login keychain by an older Fletch shows as untrusted, with a note to rerun `fletch tls trust`. It never creates a CA. |
| `fletch tls cert <host> [host...] [--json]` | Mints (or reuses) a leaf certificate with those names as SANs and prints its path. The file holds the certificate and its private key, so the cert and key paths are the same. Names may be `*.localhost`-style wildcards. |

`--json` of `tls status` has `ca`, `ca_file`, `ca_key_file`, `store_dir`, `fingerprint`, `subject`, `not_after`, `expired`, `trusted`, `trust_store`, `detail`, and `certs`.

### fletch dns, link, unlink, sites, and proxy

Mode B gives every app a real name, `https://<name>.test`, and its dashboard `https://dashboard.<name>.test`, on port 443.

| Command | Does |
| --- | --- |
| `fletch dns setup [--tld test] [--port 53535] [--dry-run]` | Sends the TLD to the local DNS responder. macOS: writes `/etc/resolver/<tld>` (`nameserver 127.0.0.1`, `port <port>`), which covers every name under the TLD. Linux and Windows: writes a fenced `# BEGIN FLETCH` / `# END FLETCH` block of the linked sites to the hosts file (a hosts file has no wildcards, so rerun it after `link` or `unlink`). These files need root: without it the command fails and names the `sudo fletch dns setup` line to run. `--dry-run` prints the change. |
| `fletch dns teardown [--tld test] [--dry-run]` | Removes the resolver file or the hosts block, nothing else in the hosts file. |
| `fletch dns status [--tld test] [--json]` | Whether the setup is in place, the file, and (macOS) the port. |
| `fletch link [name] [--app-addr host:port] [--dash-addr host:port] [--tld test]` | Registers an app in `sites.json`. `name` defaults to the working directory's name. `--app-addr` defaults to the port of a `fletch dev` running in this directory, else `127.0.0.1:3000`; `--dash-addr` to the app port plus 1000. Addresses must be loopback. Takes effect in a running proxy at once. |
| `fletch unlink [name]` | Removes a site. Exits 1 when it was not linked. |
| `fletch sites [--json]` | Lists the sites: name, URL, app and dashboard addresses, directory. |
| `fletch proxy [--http-addr 127.0.0.1:80] [--https-addr 127.0.0.1:443] [--dns-addr 127.0.0.1:53535] [--tld test] [--json]` | Runs the HTTPS reverse proxy, the HTTP-to-HTTPS redirect (308), and the DNS responder until SIGINT or SIGTERM. It proxies WebSockets and server-sent events, keeps the public `Host` for the app, and forwards the dashboard with a loopback `Host` plus `X-Forwarded-Host` and `X-Forwarded-Proto`. A stopped app gets a 502 page and an unknown name a 404 page that lists the linked sites. Leaves are minted per name under the TLD. `--json` prints one line with the bound addresses when it is ready. It listens on loopback only by default, and `dashboard.<site>.<tld>` answers loopback peers only (403 otherwise). Binding loopback ports 80 and 443 needs root (`sudo fletch proxy`; `CAP_NET_BIND_SERVICE` on Linux), or use `--http-addr 127.0.0.1:8080 --https-addr 127.0.0.1:8443`. |

A typical setup, once: `fletch tls trust`, `sudo fletch dns setup`. Per app: `fletch dev`, then in another terminal `fletch link` and, once, `fletch proxy`.

## fletch gen

Writes `_crest.go` (Crest), `_bind.go` (router binders), `fletch_json.go` (`AppendJSON` for types marked `//fletch:json`; see [routing-and-auth.md](routing-and-auth.md)), each module's `schema_gen.go` (Nock rows, inputs, and columns; see [data-and-migrations.md](data-and-migrations.md)), and `commands/commands_gen.go` (see App commands). Directories default to `./...`. `fletch gen openapi [--out openapi.json]` writes an OpenAPI 3.1 document from the routes.

## fletch check --json

Prints diagnostics in one shape: `code`, `severity`, `file`, `line`, `col`, `message`, `hint`, `fix`. Exit code 1 when any has severity `error`.

| Range | Checks |
| --- | --- |
| W01xx | Routes: duplicate names, duplicate method and path, invalid patterns |
| W02xx | Auth: inputs without `Authorize` or `fletch.Public`, `Authorize` that only returns nil |
| W03xx | Templates and plugins, from the Crest compiler; `GO` for Go errors mapped to `.crest` positions; W0343 with `--cold-plugins`; W0314 (warning) payment card fields; W0315 (warning) the standard Alpine build without `'unsafe-eval'` chosen in code, see [alpine.md](alpine.md) |
| W04xx | Assets: `asset("...")` naming a missing file |
| W05xx | Layout: W0510 module boundary, W0511 table ownership, W0512 unmounted module, W0513 schema drift, W0514 stale OpenAPI, W0515 invalid schema, W0516 Fletch-managed skills, Fletch's or an ecosystem module's, stale, missing, or retired (run `fletch ax sync`); islands (W0501 to W0503). See [modules.md](modules.md) |
| W08xx | Hosts: W0800 invalid or ambiguous Host pattern, or a host and path parameter with one name; W0801 (warning) non-infrastructure root routes while Host groups fall through; W0802 the ask endpoint inside a Host group; W0803 `domains.AskHandler` without a guard option; W0804 (warning) a Live handler without `live.WithHostBinding()`. See [hosting.md](hosting.md) |
| W07xx | Sight admin panels (runs when `go.mod` requires `fletch.page/sight`): W0700–W0709, every diagnostic links to `Doc: sight/sight`. See the table below and `fletch docs show sight/sight` |

### Admin checks (`W0700`–`W0709`)

When `go.mod` requires `fletch.page/sight`, `fletch check` validates panel wiring, schema columns, actions, relations, and security defaults:

| Code | Severity | Checks |
| --- | --- | --- |
| `W0700` | error | Field bound to a column missing from `snapshot.json` |
| `W0701` | warning | `Money` field on a column that is not an integer of minor units |
| `W0702` | error | Queued action's `JobKind` has no matching `quiver.Handle` |
| `W0703` | error | Relation or filter targets a resource the panel does not register |
| `W0704` | warning | `Sensitive` field has no `Can` |
| `W0705` | info | `Sortable` field's column has no index |
| `W0706` | error | Resource has no `Key` or no `Title` |
| `W0707` | error | `RequireTxAudit` used without the panel's `WithTxAudit` |
| `W0708` | warning | Panel not open to `*` uses `NockRepo` with neither `Scope` nor `Unscoped` |
| `W0709` | warning | `RecordPage` has no `Can` |

## fletch db

`fletch db generate [name]` diffs `modules/*/schema/schema.go` and `modules/*/schema.go` against `database/migrations/snapshot.json` and writes a migration; `fletch db migrate|rollback|status|fresh|seed` run the built-in migrator on SQLite or Postgres. See [data-and-migrations.md](data-and-migrations.md).

## App commands

An app's binary has its own command line when `main` ends with `app.Main(ctx)` (or calls `app.RunCLI(ctx, os.Args[1:])`):

```go
func main() { app.New().Main(context.Background()) }
```

Built-in commands:

| Command | Does |
| --- | --- |
| `serve [--addr host:port] [--dev [--https]] [--dashboard-addr 127.0.0.1:port] [--no-dashboard]` | Serves HTTP and runs the job queue's workers (unless `fletch.WithoutQueueWorker`) until SIGINT or SIGTERM, then shuts down gracefully. Address: `--addr`, then `FLETCH_ADDR`, then `:$PORT`, then `:8080`. Prints the startup banner (see Terminal output). `--dev` (or `FLETCH_DEV=1`) adds the request log and the dev dashboard. It is the default: no command, or a leading flag, runs `serve`, so `go run ./cmd/<name>` and `fletch dev` work unchanged. |
| `migrate [--dir database/migrations] [--dsn <dsn> [--driver sqlite]] [--status] [--dry-run]` | Applies pending `*.sql` migrations to the `fletch.WithDB` database, or to `--dsn` opened with a `database/sql` driver the app links. `--status` lists each as applied or pending; `--dry-run` lists what would run. Neither writes to the database. |
| `work [--queues a,b]` | Runs the job queue's workers without HTTP until SIGINT or SIGTERM, also when the web process uses `fletch.WithoutQueueWorker`. `--queues` limits it to the named queues, each with its configured concurrency. It refuses the in-process default queue, which another process cannot share. |
| `jobs list\|stats\|retry <id>\|cancel <id>\|pause <queue>\|resume <queue>` | Lists and manages stored jobs (`--queue`, `--state`, `--limit`, `--json`). Needs a queue shared between processes. See [quiver.md](quiver.md). |
| `routes [--host <host>] [--json]` | Lists the registered routes. When any route is in a Host group a `HOST` column appears; an app without Host groups prints the same columns as before. `--host` lists only what a request for that host reaches (its group, then, with fallthrough on, the host-agnostic routes), using the router's own matcher. See [hosting.md](hosting.md). |
| `help [command]` | Lists the commands, or one command's flags. |

Add commands with `fletch.WithCommands(...)` or `app.Command(...)`. A command is a `cli.Command` from `fletch.page/cli`, a standard-library-only module: a name, a summary, a usage line, a `Flags func(*flag.FlagSet)`, and `Run(ctx, *cli.Context) error`. Flags may come before or after positional arguments. `fletch.AppFrom(ctx)` returns the app and `fletch.DB(ctx)` its database. Return `cli.Exit(code)` to exit with a specific code; a bad command line exits 2 and any other error 1. A command named like a built-in replaces it.

Put commands in `commands/` (`fletch make command <name>`): every exported `func X() cli.Command`, and every exported type with a `Command() cli.Command` method, is collected by `fletch gen` into `commands/commands_gen.go`, which provides `All() []cli.Command` and `Register(*fletch.App)`. The app passes `fletch.WithCommands(commands.All()...)`.

The fletch CLI runs them too. In an app directory, any command that is not a fletch command runs as an app command: `fletch seed-demo --reset`, `fletch serve`, `fletch migrate --status`. It builds the app into `.fletch/bin/app` when its sources changed and runs it with the terminal's stdin, stdout, and stderr, relays SIGINT and SIGTERM, and exits with its exit code. `fletch app <command> [args...]` (or `fletch run`) always runs the app, for a command that shares a name with a fletch command such as `dev`. `fletch help` lists the app's commands under "App commands", from `.fletch/bin/app --fletch-commands --json`, cached in `.fletch/bin/app.commands.json` until the binary is rebuilt. `fletch db migrate` does not build the app: it applies `database/migrations` to the database in `DATABASE_URL`, else `storage/app.db`.

## fletch config and fletch credentials

- `fletch config show [--env <name>] [--json]`: every config value with its source, env var, and the files read; secrets are always masked.
- `fletch config check [--env <name>]`: YAML, `${VAR:?msg}`, credentials, and the app's typed validation; every problem listed, exit 1 on any.
- `fletch config env-example [--write]`: `.env.example` from the `config/*.go` tags and `config/**/*.yaml` placeholders; secrets stay empty.
- `fletch credentials init|edit|show [--env <name>]`: the AES-256-GCM encrypted `config/credentials.yaml.enc`. `edit` takes `--set key.path=value` (repeatable) or `--from-file`, else opens `$VISUAL` or `$EDITOR`; `show` takes `--redacted` and `--get key.path`.
- `fletch new <name> --single-config`: one `config/app.yaml` instead of one file per section.

[config.md](config.md) has the details.

## fletch storage

- `fletch storage ls [prefix] [--disk <name>] [--delimiter /] [--limit 100] [--cursor <c>] [--json]`: a page of folders and objects.
- `fletch storage stat <key> [--disk <name>] [--json]`: size, type, modified, ETag, SHA-256, and the rest of an object's metadata.
- `fletch storage put <key> <local-file|-> [--disk <name>] [--content-type <t>] [--cache-control <v>] [--visibility public|private] [--json]`: upload a file, or stdin with `-`.
- `fletch storage get <key> [dest-file|-] [--disk <name>]`: download to a file, or to stdout.
- `fletch storage rm <key...> [--disk <name>] [--prefix] [--json]`: remove keys, or with `--prefix` everything under each prefix (an empty prefix is refused).
- `fletch storage sign <key> [--disk <name>] [--ttl 15m] [--method GET|PUT] [--content-type <t>] [--max-size <bytes>] [--json]`: a time-limited download or upload URL.

The disks are read from `config/storage.yaml` (or the `storage:` block of `config/app.yaml`); `--disk` picks one and the default is `storage.default`. With no config, a `storage/` directory is the local disk `local`. [storage.md](storage.md) has the config format and the rest of Storage v2.

## fletch ax

- `fletch ax inspect storage [--json]`: the configured disks, the default disk, each disk's provider, capabilities (`list`, `copy`, `batch_delete`, `range`, `options`, `meta`, `upload_signer`), and redacted settings. It asks the app when it can be inspected (`"source": "app"`) and reads `config/storage.yaml` otherwise (`"source": "config"`). Signing keys and access keys are never printed. The `storage` entry of `subsystems` carries the same `default` and `disks`.
- `fletch ax inspect hosts [--json]` lists the Host groups in precedence order (exact hosts, parameter patterns in matching order, then `*`) with their route counts, whether unmatched requests fall through to host-agnostic routes, the `WithForwarded` trust (proto, host, trusted peers), and whether the on-demand TLS ask path `/_fletch/tls/ask` is registered, and in which group. `routes` entries carry `host` when the route is in a Host group. See [hosting.md](hosting.md).
- `fletch ax inspect admin [--json]` inspects mounted admin panels: panels, resources, fields, filters, lenses, relations, actions, pages, and dashboard widgets. It builds the app binary and runs it with `--fletch-inspect`, without starting the server; with no app it prints `[]`. `ax` stays stdlib-only (`Registry.SetAdmin`, `Registry.Admin()`, `InspectReport.Admin`), receiving panel metadata, installed plugins included, from `panel.InspectJSON()`. See `fletch docs show sight/sight`.
- `fletch ax inspect [subsystems|assets|images|elements|commands|config] --json`: the active providers, asset pipeline, image presets, Crest elements, the app's commands, and its redacted configuration (see [config.md](config.md)). It builds the app (cached in `.fletch/bin/app`) and runs it with `--fletch-inspect`, which never starts the server, and reads elements from `.fletch/bin/compiler describe --json`.
- `fletch ax sync [--agents=<list>]` (alias `fletch ax init`): writes the `AGENTS.md` block, `.agents/skills/*/SKILL.md`, `.mcp.json`, and `.fletch/docs.index.json`, plus the files of each chosen agent. `AGENTS.md` is the one instruction file; tools that want another name can point at it themselves. `--agents` takes a comma-separated list from `claude`, `cursor`, `codex`, `gemini`, `vscode`, `opencode`. `fletch ax init` is the same command, and asks which agents to set up when run in a terminal with none recorded (an empty answer picks `claude`).

Agent files, by agent:

| Agent | Files |
| --- | --- |
| `claude` | `.mcp.json` (always written), `.claude/skills/` |
| `cursor` | `.cursor/mcp.json`, `.cursor/rules/fletch.mdc` |
| `codex` | `.codex/config.toml` |
| `gemini` | `.gemini/settings.json` |
| `vscode` | `.vscode/mcp.json` |
| `opencode` | `opencode.json` |

- The choice is recorded in `.fletch/ax.json`, so a plain `fletch ax sync` repeats it.
- Files in `.ai/guidelines/*.md` (sorted by name) join the `AGENTS.md` block up to its 150-line budget. The rest goes to `.agents/skills/app-guidelines/SKILL.md`.
- `.ai/skills/*` are copied into the agents' skill directories; sync does not overwrite a skill you wrote.
- `fletch upgrade` leaves a temporary `.agents/skills/upgrade-<from>-to-<to>/SKILL.md` guide for the version jump. The next `fletch ax sync` removes it.

The skills come from the `skills/` directory of the Fletch module the app pins (`go list -m`), or the copy built into the CLI. `skills/fletch/` is also a standalone skill you can install anywhere: `skills/fletch/SKILL.md` routes to the topic skills under `skills/fletch/topics/`. Each skill `fletch ax sync` writes carries a `<!-- fletch:managed skill=<name> ... -->` line after its frontmatter. Sync rewrites those files in place and deletes managed skills this version no longer ships. A skill directory without the line is yours: sync never changes or deletes it, even under a Fletch skill's name, so deleting the line is how you keep your own edits. `fletch check` warns (W0516) when a managed skill is out of date, missing, or retired.

Every ecosystem module the app resolves (`go list -m all`), such as `sight`, `aikit`, `domains`, or `tally`, adds the skills of its own `skills/` directory: `skills/<name>/SKILL.md` for one skill, or `skills/<pkg>/topics/<name>/SKILL.md` for several. They are written beside Fletch's, listed in `AGENTS.md` with the module's name, and their marker records the module and version (`<!-- fletch:managed skill=sight source=fletch.page/sight@v0.3.0 ... -->`). Upgrading the module rewrites them in place; removing it from `go.mod` prunes them. When `go list` fails, sync leaves module skills as they are. A module's skill never replaces a Fletch skill of the same name; sync warns instead.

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

`fletch inspect <tool> --json [--args '{"key":"value"}']` runs one tool. `fletch mcp` serves the same tools over stdio MCP, through `fletch.page/aikit/mcp`. It also offers the docs as resources (`fletch-docs://<id>`, for example `fletch-docs://quiver`, and `fletch-docs://sight/plugins` for an ecosystem module in `go.mod`) and the topic skills, Fletch's and those modules', as prompts. `fletch mcp` lives in the fletch command (`cmd/fletch/runner`), so compiled app binaries do not link `aikit/mcp`.

Static tools work from source; runtime tools need `fletch dev`, and say so in a structured error when it is not running.

| Tool | Needs | What it does |
| --- | --- | --- |
| `app_info`, `routes`, `components`, `commands`, `check`, `state_plan`, `docs_search`, `ax_inspect` | source | As listed by `fletch ax inspect` and `fletch docs search` |
| `url_for` | source | The URL of a named route from `name` and `params`; absolute with `base`, a Host group, or a running `fletch dev` |
| `db_connections` | source | Driver, DSN with the password redacted, read replica, and pool stats (live with `fletch dev`). Also a section of `ax_inspect` |
| `schema` | source | Declared tables, columns, keys and indexes. `live: true` reads the dev database instead and needs `fletch dev` |
| `record_rule` | source | Writes `.ai/rules/<slug>.md` with `globs:` front matter from `title`, `rule`, `globs` and `description`, and rewrites `.ai/rules/index.md`. Not read-only |
| `live_state`, `query`, `jobs` | `fletch dev` | Live sessions, read-only SQL, and queued, running and failed jobs |
| `logs` | `fletch dev` | Dev app and orchestrator log lines; filter with `n`, `contains`, `level` and `since` |
| `browser_logs` | `fletch dev` | Browser console output, uncaught errors and unhandled rejections from pages served by `fletch dev` (`n`, `level`, `since`) |
| `last_error` | `fletch dev` | The last build or runtime error |

### fletch mcp inspect

`fletch mcp inspect <url> [flags]` and `fletch mcp inspect [flags] -- <command> [args...]` connect to any Streamable HTTP or stdio MCP server and list its tools, resources, resource templates and prompts. `--call <tool> [--args '{...}']`, `--read <uri>`, `--prompt <name> [--prompt-args '{...}']`, `--bearer-env <VAR>`, `--protocol <version>` and `--json` are described in aikit's MCP docs (`fletch docs show aikit/mcp` when the app requires aikit).

## fletch docs

`fletch docs` (or `fletch docs list [--json]`) lists the doc topics bundled with this Fletch version, then those of every ecosystem module (`fletch.page/sight`, `fletch.page/aikit`, ...) in `go.mod` as `<module>/<topic>` (for example `sight/plugins` or `aikit/agents`). `fletch docs show <topic>` prints one, such as `fletch docs show quiver` or `fletch docs show sight/plugins`. `fletch docs path` prints the docs directory of the Fletch version in `go.mod`. `fletch docs search "<query>" [--json]` searches them all offline; `fletch ax sync` writes the index, and search rebuilds it when the modules in `go.mod` changed since.

## Static Site Scaffolding

```sh
fletch new <name> --site
```

Writes a marketing or docs site with no database: `content/docs/*.md` (Markdown collection), Crest pages in `modules/site/` and `ui/layouts/`, and `bootstrap/static.go`, which wires `fletch.page/static` and registers its `export` and `preview` commands. `fletch dev` serves it live and reloads the browser when `content/` changes, `fletch export` writes `dist/`, and `fletch preview` serves `dist/` with the host's rules. The last export's report is kept at `.fletch/static/last-export.json` and shown in the dev dashboard's Static panel. `--site` cannot be combined with `--template`, `--single-config`, `--js`, or `--pm`.

### fletch export

Export the site to static files for a host:

```sh
fletch export --target cloudflare --url https://example.com
```

`fletch export [args...]` builds the app as `fletch build` does, then runs `bin/<app> export [args...]`. Build progress goes to stderr, so stdout carries only the export's own output, and the app's exit code is returned as is. The `export` command comes from `fletch.page/static`; an app that does not register it has no export.

| Flag | Does |
| --- | --- |
| `--out <dir>` | Output directory (default `dist`). |
| `--target <host>` | `cloudflare` (default), `vercel`, `netlify`, `github-pages`, or `plain`; writes that host's redirect, header, and config files. |
| `--url <url>` | Public site URL for canonical links, the sitemap, and feeds (default: `static.URL`, then `APP_URL`). |
| `--backend <url>` | Split deploy: the Fletch backend's origin that Live shells and dynamic routes point at (default: `static.Backend`, then `$FLETCH_BACKEND_URL`). With `--serve`, `auto` starts this app as the backend. |
| `--verify-backend` | Split deploy: before writing, check over the network that the deployed backend serves this export's contract (`S031`–`S036`). `--require-build-match` turns a build mismatch (`S032`) into an error. |
| `--verify` | Render every page twice and report differences (`S006`). |
| `--json` | Print the export report as JSON. |

`./app export --help` lists the rest (`--base`, `--drafts`, `--dry-run`, `--allow`, `--serve`, and the host-specific flags). The app also gets `verify-backend` and `topology` commands for split deploys; see [deployment.md](deployment.md#split-deploy-static-frontend--fletch-backend).

## Agent Kit Scaffolding

Scaffold a new agent application with:

```sh
fletch new <name> --template agent
```

The agent template generates the canonical modular monolith layout with:

- `modules/assistant/` containing `agent.go`, `tools.go`, `schema.go`, `bot.go`, `views/chat.crest`, and `evals/assistant_eval_test.go`.
- `config/ai.yaml` with config-driven model names (no hard-coded model IDs or prices) and disabled MCP entries ready to opt into.
- SQLite and `quiver/sqlite` configured by default.
- `AGENTS.md` (no `CLAUDE.md`).

### Agent Generators

Add pieces to an existing module (defaulting to `--module assistant`) with `fletch make`:

```sh
fletch make agent <name> [--module assistant]
fletch make tool <name> [--module assistant]
fletch make eval <name> [--module assistant]
fletch make mcp-server <name> [--module assistant]
```

`fletch make eval` writes `modules/<module>/evals/<name>_eval_test.go` with the `//go:build eval` tag already set.

### Standalone Example

If you want to use `ai`, `ai/agent`, and `ai/mcp` outside a full Fletch application, see `examples/standalone-ai` for a standalone agent and MCP server with no meta-module dependency.

## Running Evals (`fletch test --evals`)

```sh
fletch test --evals [--baseline <file>] [--tolerance 0.05] [--json] [packages and go test flags...]
```

`fletch test --evals` wraps `go test -tags eval ./...` and manages baseline regression checks:

- Writes a JSON report to `.fletch/evals/<ts>.json` (using `FLETCH_EVAL_REPORT_DIR` / `eval.ReportDirEnv`).
- Diffs results against `--baseline <file>`, or the newest report in `.fletch/evals` when `--baseline` is omitted.
- Exits non-zero if any case fails or regresses by more than `--tolerance` (default `0.05`).
- Pass `--json` for machine-readable output, and forward any standard package patterns or `go test` flags after the Fletch flags.
