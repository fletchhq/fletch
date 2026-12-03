# Fletch

Fletch is an all-Go full-stack web framework. Crest (`.crest` files) is its HTML-first template language. Everything builds with `CGO_ENABLED=0` and needs no Node.

Each subsystem is its own Go module and works without the rest:

| Module | What it is | Fletch modules it may import |
| --- | --- | --- |
| `crest` | Template runtime, `crest/ast`, `crest/plugin`, `crest/slot` | none |
| `crest/tools` | Compiler, plugin build host, `crest` CLI | `crest` |
| `router` | Radix router with typed JSON routes | none |
| `live` | Live sessions, wire protocol, browser runtime | `crest/slot` only |
| `assets`, `assets/pipeline` | Asset resolver; build pipeline | `assets` (pipeline only) |
| `images` | Image service interfaces and presets | none |
| `ax` | Inspect registry and diagnostics | none |
| `github.com/fletchhq/fletch` | This meta-module: `fletch.New`, built-in elements, CLI | all of the above |

`depgraph_test.go` enforces these rules with `go list` in module mode.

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

- `<f:icon name="lucide:check" size="16" class="..." />` inlines `assets/icons/lucide/check.svg` at build time. `name` must be a constant.

## CLI

```sh
go run ./cmd/fletch ax inspect --json     # subsystems, assets, images, elements
go run ./cmd/fletch inspect routes --json
```

## Development

```sh
CGO_ENABLED=0 go test -race ./... && go vet ./...                          # workspace (go.work)
GOWORK=off CGO_ENABLED=0 go test -race ./... && GOWORK=off go vet ./...    # meta-module alone
```

`examples/` is outside `go.work`, so each example builds as a standalone consumer.

## License

MIT or Apache-2.0, at your option.
