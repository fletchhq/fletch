# Fletch

Fletch is an all-Go full-stack web framework. Crest (`.crest` files) is its HTML-first template language. Everything builds with `CGO_ENABLED=0` and needs no Node.

Website: **[fletch.page](https://fletch.page)** · Documentation: **[fletch.page/docs](https://fletch.page/docs)**

## Quick start

```sh
go install github.com/fletchhq/fletch/cmd/fletch@latest
fletch new shop && cd shop     # a runnable app: modules, config, migrations, tests, AGENTS.md
go mod tidy                    # fetch Fletch modules and populate go.sum
fletch dev                     # rebuilds on save, CSS swap, error overlay, dev dashboard
```

When you are ready to ship a single `CGO_ENABLED=0` binary (stop `fletch dev` first):

```sh
fletch build -o bin/shop       # fletch gen, assets, then a CGO_ENABLED=0 binary
```

`fletch new` prints the next step. `go test ./...` runs the scaffold's tests, `fletch check` reports route, template, module, and schema problems, and `fletch --help` lists every command.

## Layout

`fletch new` writes a modular monolith: one directory per domain under `modules/`, no `internal/`, no `cmd/<name>/`.

```
main.go                thin entry: bootstrap.App().Main(ctx)
bootstrap/app.go       config, database, and the modules passed to app.Mount(...)
config/                typed config structs and YAML
modules/<domain>/      module.go, routes.go, handlers.go, service.go, schema.go, store.go,
                       views/*.crest, jobs.go, events.go, policy.go, *_test.go
ui/layouts/            shared page layouts (<slot:head>, <slot:scripts>)
ui/components/         shared Crest UI primitives
ui/partials/           shared app fragments: nav, header, flash
ui/emails/             Crest email templates (fletch make email); rendered with mail.RenderHTML
commands/              app commands (fletch make command)
resources/  public/    CSS and JS sources; static files
database/              migrations/ (SQL and snapshot.json), seeders/
storage/  tests/       local disk, SQLite file; app-level tests
.fletch/               caches, the scaffold manifest (never edit)
```

A module owns its tables and talks to other modules only through its `Service` and events; `fletch check` enforces it. See `docs/modules.md`.

## Modules

Each subsystem is its own Go module and works without the rest:

| Module | What it is | Fletch modules it may import |
| --- | --- | --- |
| `crest` | Template runtime, `crest/ast`, `crest/plugin`, `crest/slot` | none |
| `crest/tools` | Compiler, plugin build host, `crest` CLI | `crest` |
| `router` | Radix router with typed JSON routes, webhooks, secure headers, rate limits, SSE | none |
| `live` | Live sessions, wire protocol, browser runtime | `crest/slot` only |
| `nock` (`nock/sqlite`, `nock/postgres`) | Declarative schema DSL, offline differ, migrator, typed query builder (v1.4) | none |
| `quiver` (`quiver/sqlite`, `quiver/postgres`, `quiver/sqs`) | Job queue v2: typed jobs, unique and transactional enqueue, schedules (v1.5) | none |
| `pubsub` (`pubsub/postgres`, `pubsub/nats`, `pubsub/sns`, `pubsub/redis`) | Typed events, consumer groups, patterns, outbox (v1.6) | none |
| `config` (`config/aws`) | Layered typed configuration, encrypted credentials (v1.7) | none |
| `storage` (`storage/s3`, `storage/blob`, `storage/variants`) | Multi-disk object storage, signed URLs, attachments (v1.8) | none |
| `cache`, `mail`, `auth`, `audit`, `obs`, `pdf` | Cache, mail, sessions and auth, audit log, observability, PDFs | none |
| `data` | Read-only transactions and database helpers | none |
| `assets`, `assets/pipeline` | Asset resolver; build pipeline | `assets` (pipeline only) |
| `images` | Image service interfaces and presets | none |
| `ax` | Inspect registry and diagnostics | none |
| `cli` | Command runner for the app's own command line | none |
| `github.com/fletchhq/fletch` | This meta-module: `fletch.New`, built-in elements, the `fletch` CLI | all of the above |

`depgraph_test.go` enforces these rules with `go list` in module mode.

### Ecosystem modules

Larger features live in their own repositories and build on the leaf modules above. The meta-module never requires them; `fletch.MountAdmin` and `fletch.DevPanel` take them through structural interfaces.

| Module | What it is | Docs and skill |
| --- | --- | --- |
| [`github.com/fletchhq/sight`](https://github.com/fletchhq/sight) | Sight: admin panels over Nock tables, plugins, `sighttest` (was `fletch/admin`) | `sight/sight`, `sight/plugins`; skill `sight` |
| [`github.com/fletchhq/aikit`](https://github.com/fletchhq/aikit) | AI SDK: providers, tools, MCP, agents, Converse bots, evals (was `fletch/ai`) | `aikit/ai`, `aikit/mcp`, `aikit/agents`, `aikit/converse`; skills `ai`, `mcp`, `agents`, `converse` |
| [`github.com/fletchhq/domains`](https://github.com/fletchhq/domains) | Custom domains: normalization, cached resolver, TLS ask, DNS verification (was `fletch/domains`) | `domains/domains`; skill `domains` |
| [`github.com/fletchhq/tally`](https://github.com/fletchhq/tally) | Billing: `tally/stripe` (was `fletch/billing/stripe`) | `tally/stripe`; skill `tally` |

Their docs and agent skills ship with each module. `fletch ax sync` (and `fletch upgrade`) discovers every `github.com/fletchhq/*` module in the app's `go.mod`, writes its skills to `.agents/skills/` and lists them in `AGENTS.md`, and prunes them when the module goes away; `fletch docs list|show|search` and `fletch mcp` serve their docs as `<module>/<topic>`.

The CLI side of v1.4 to v1.8: `fletch make` generators, `fletch db generate|migrate|rollback|status|fresh|seed`, `fletch gen`, `fletch build` (generate, assets, and a `CGO_ENABLED=0` compile in one step), `fletch mod sync` (point a local-checkout app's `go.mod` at every Fletch module), `fletch upgrade`, `fletch storage`, `fletch jobs`, and `fletch config`.

## App

```go
app := fletch.New(
	fletch.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/", fletch.Live(func() live.Component { return &pages.Counter{} }))
	}),
	fletch.WithImages(images.New(images.WithPresets(presets.All...))),
)
http.ListenAndServe(":8080", app.Handler())
```

Every subsystem has a default that needs no external service: disk storage under `data/uploads`, an in-process cache, queue, session store, and pub/sub, and a mail outbox that sends nothing. Swap one with its option: `WithStorage`, `WithCache`, `WithQuiver`, `WithSessions`, `WithAuth`, `WithPubSub`, `WithMailer`, `WithAssets`, `WithImages`.

## Configuration

`github.com/fletchhq/fletch/config` loads layered, typed settings into a struct: `default` tags, `config/*.yaml` (one file or one per section), `config/environments/<env>.yaml`, AES-256-GCM encrypted credentials (`fletch credentials`), `.env` files, providers such as AWS SSM, then the OS environment, with `${VAR:-default}` interpolation and every problem reported at once. A provenance report with secrets masked feeds `fletch config show`, `fletch config check`, `fletch config env-example`, `fletch ax inspect config`, and the dev dashboard's Config panel. See `docs/config.md`.

## Storage

`github.com/fletchhq/fletch/storage` is a stdlib-only object storage contract with a multi-disk `Manager` (`fletch.WithStorageManager`), optional interfaces for listing, copying, batch deletes, ranges, options, and metadata, HMAC-signed local disks with direct uploads, and `Disk`, `Memory`, and `storagetest.Fake`. `storage/s3` adds S3, R2, MinIO, and Spaces; `storage/blob` adds attachments with direct uploads; `storage/variants` adds cached image variants. `fletch storage ls|stat|put|get|rm|sign`, `fletch ax inspect storage`, and the dev dashboard's Storage panel work on the disks in `config/storage.yaml`. See `docs/storage.md`.

## Crest element plugins

List plugins in `fletch.plugins.go` at the app root:

```go
//go:build fletchbuild

package main

import (
	"github.com/fletchhq/fletch/cmd/fletchbuild"
	"github.com/fletchhq/fletch/elements/icon"
)

func main() { fletchbuild.Main(fletchbuild.Elements(icon.Element())) }
```

Build the compiler with `CGO_ENABLED=0 go build -tags fletchbuild -o .fletch/bin/compiler ./fletch.plugins.go`, then run `.fletch/bin/compiler describe --json` or `.fletch/bin/compiler compile ./...`.

Built-in elements use only the public `crest/ast` and `crest/plugin` API:

- `<f:icon name="lucide:check" size="16" stroke="1.75" class="..." />` inlines `assets/icons/lucide/check.svg` at build time. `name`, `size`, `class`, and `stroke` also take Go expressions; a dynamic `name` renders from the set installed with `iconset.Use` (see [docs/crest-plugins.md](docs/crest-plugins.md#ficon)).

## CLI

```sh
fletch --help                  # every command; fletch <command> --help for one
fletch ax inspect --json       # subsystems, assets, images, elements
fletch inspect routes --json
fletch docs                    # list the bundled docs; fletch docs show <topic>
```

## Development

```sh
CGO_ENABLED=0 go test -race ./... && go vet ./...    # workspace (go.work), from any module directory
```

Every published `go.mod` requires its sibling Fletch modules at the release version, with no `replace`, so `go install ...@<version>` and apps resolve the published modules. `go.work` points the workspace at this checkout instead. The module-graph tests (`depgraph_test.go`) and the API freeze check each module alone in module mode, against this checkout.

`examples/`, `bench/techempower`, `auth/dbcheck`, `cache/sqlitecheck`, and `live/client/sizecheck` are not published. They are outside `go.work`, keep local `replace` directives, and build with `GOWORK=off` as standalone consumers.

Releases tag the root module `vX.Y.Z` and every published submodule `<dir>/vX.Y.Z`; `scripts/release-tags.sh` lists them.

## License

MIT or Apache-2.0, at your option: [LICENSE-MIT](LICENSE-MIT), [LICENSE-APACHE](LICENSE-APACHE).
