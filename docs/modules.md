# Modules

`fletch new` writes a modular monolith: each domain is a vertical slice under `modules/<domain>/` that owns its routes, handlers, tables, views, jobs, and events. There is no `internal/`, no `cmd/<name>/`, and no `tools/` directory.

## Layout

```
main.go                thin entry: bootstrap.App().Main(ctx)
bootstrap/app.go       config, database, storage, and app.Mount(...)
config/                typed config structs; config/*.yaml
modules/<domain>/      module.go  routes.go  handlers.go  service.go  store.go
                       schema/schema.go  schema/schema_gen.go
                       views/*.crest  jobs.go  events.go  policy.go  *_test.go
ui/layouts/            shared page layouts
ui/components/         shared Crest UI primitives
ui/partials/           shared app fragments: nav, header, flash
ui/emails/             Crest email templates, rendered with mail.RenderHTML
commands/              app commands; commands_gen.go is generated
resources/             CSS and JS sources
public/                static files and built assets
database/              migrations/ (SQL, snapshot.json), seeders/
storage/               the local disk and the SQLite file
tests/                 app-level tests
.fletch/               caches and scaffold.json
```

## Shared UI

Everything shared between modules lives under `ui/`, one Go package per directory:

- `ui/layouts/`: page shells. The scaffold's `layouts.App` renders the page in its `<slot />`; a page adds tags to `<head>` with `<slot:head>` and scripts after the app's own with `<slot:scripts>`.
- `ui/components/`: small Crest primitives such as `components.Badge`.
- `ui/partials/`: app fragments that layouts and pages share, such as `partials.Nav`.
- `ui/emails/`: Crest email templates and their table-based `emails.Layout`. `fletch make email <name>` writes `ui/emails/<name>.{go,crest}` and, when they are missing, `layout.{go,crest}`; it never overwrites an existing layout, even with `--force`. A `PascalCase` or `kebab-case` name is turned into snake_case; `layout` and names ending in `_test`, `_crest`, or a GOOS/GOARCH suffix (`_linux`, `_arm64`, ...) are rejected because Go would skip or collide with the file.

Render an email into `mail.Message.HTML` with `mail.RenderHTML`, which takes any value with `Render(context.Context, io.Writer) error` (every Crest component), so `mail` stays standard-library only:

```go
// mailer/mailer.go
html, err := mail.RenderHTML(ctx, emails.Welcome{Subject: "Welcome", Name: user.Name})
if err != nil {
	return err
}
return m.Send(ctx, mail.Message{From: from, To: []string{user.Email}, Subject: "Welcome", HTML: html, Text: "Welcome, " + user.Name})
```

Email templates compile with `fletch gen` like any other `.crest` file, and `ui/emails/` may be imported by `mailer/` and every module.

A view uses them as qualified tags. Its package imports them in a `.go` file (a blank import is enough), and the generated file imports them for real:

```crest
<layouts.App title={i.Name}>
  <slot:head><meta name="description" content={i.Summary}></slot:head>
  <h2>Notes <components.Badge label={i.NoteCount()} /></h2>
</layouts.App>
```

A module's own views stay in `modules/<domain>/views/`, CSS and JS sources in `resources/`, and built or static files in `public/`.

## A module

A module implements `fletch.Module`:

```go
type Module interface {
	Name() string
	Register(a *App) error
}
```

`Register` adds the module's routes, job handlers, and subscriptions to the app. The scaffold's modules call `m.routes(a)` and `m.jobs(a)`. `bootstrap/app.go` passes them to `app.Mount(...)`:

```go
if err := app.Mount(home.New(db, "shop"), posts.New(db)); err != nil { ... }
```

`Mount` registers in order and fails on an empty or repeated name or on any `Register` error.

A module exposes a `Service` (its public API) and events (`events.go`, typed pub/sub topics). Its `store.go` and its `schema/` package are private to it.

## Module schemas

A module declares its tables in `modules/<domain>/schema/schema.go` (`package schema`), and `fletch gen` writes the generated rows, inputs, and columns next to it in `schema/schema_gen.go`. Any package of the module imports them, so a sub-package such as `modules/tours/core` can query the module's tables while `modules/tours` imports `core` for its Service:

```go
import "example.com/app/modules/tours/schema"

rows, err := nock.All[schema.ToursRow](ctx, db, nock.Select(schema.Tours.AllColumns()...).From(schema.Tours))
```

`fletch make module` writes this layout. A module may instead keep `schema.go` in its root package, the layout before `schema/`; `fletch gen` then writes `schema_gen.go` beside it, and nothing else changes. A module may not have both.

To move a module to `schema/`: move `schema.go` to `schema/schema.go`, change its package clause to `package schema`, run `fletch gen`, and import the tables from the module's code as `schema.<Table>`. `fletch gen` removes the old generated `modules/<domain>/schema_gen.go`. Table ownership, `snapshot.json`, and migrations do not change: the tables still belong to `modules/<domain>`.

## fletch make

Run in the app root. Every generator takes `--json` (what was created and updated, or `{"error":{"code","message","hint"}}`) and `--force` to overwrite.

| Command | Writes |
| --- | --- |
| `fletch make module <name>` | `modules/<name>/` in full, runs `fletch gen` on it, and mounts it in `bootstrap/app.go` |
| `fletch make handler <module> <name> [--method GET] [--path /<module>/<name>]` | `handler_<name>.go`, registered in the module's `routes.go` |
| `fletch make live <module> <name>` | A Live component and its `.crest` template, registered in `routes.go` |
| `fletch make job <module> <name>` | `job_<name>.go` with its args type, registered in `jobs.go` |
| `fletch make policy <module> <name>` | A policy type, appended to `policy.go` |
| `fletch make command <name>` | `commands/<name>.go`, then regenerates `commands_gen.go` |
| `fletch make migration <name> [--sql]` | A blank `database/migrations/<timestamp>_<name>.sql` |
| `fletch make seeder <name>` | `database/seeders/<name>.go` |

Output lists `created` files and `updated` files (an edited `routes.go`, `jobs.go`, `policy.go`, or `bootstrap/app.go`), then `next:` steps. After `make module`: edit `schema/schema.go`, run `fletch gen`, then `fletch db generate create_<name>` and `fletch db migrate`.

## fletch check

`fletch check` enforces the boundaries:

| Code | Reports |
| --- | --- |
| `W0510` | Module boundary: a module imports a package inside another module, or uses another module's schema or store names (`posts.PostsRow`, `users.Users`). Call the other module's `Service`, or subscribe to its events. |
| `W0511` | Table ownership: a module's SQL or builder reads or writes a table that another module owns, or a module imports another module's `schema` package. A module's own packages may import its `schema` package. |
| `W0512` | A directory under `modules/` that `bootstrap` never mounts. |
| `W0513` | `schema.go` declares changes that no migration has: run `fletch db generate`. |
| `W0514` | `openapi.json` is stale: run `fletch gen openapi`. |
| `W0515` | An invalid `schema.go`. |

`fletch ax inspect modules` lists each module with its tables, and `fletch ax inspect schema` the whole schema.

## Ecosystem modules

App modules can build on the standalone ecosystem modules under `fletch.page`: `sight` (admin panels; `fletch make resource` and `fletch make admin-page`, also `fletch make sight` and `fletch make sight-page`), `aikit` (AI and agents; `fletch new --template agent`, `fletch make agent|tool|eval|mcp-server`), `domains` (custom domains; `fletch make module domains`), and `tally` (billing). A generator that adds one to `go.mod` says to run `go mod tidy`, then `fletch ax sync`, which installs the module's agent skills. `fletch docs show <module>/<topic>` prints its docs.

## Talking between modules

- Synchronously: import the other module's package root and call its `Service`.
- Asynchronously: publish an event from `events.go` (`PublishCreated`) and subscribe with `OnCreated`, with a group name when one replica should handle each event. See [pubsub.md](pubsub.md).
- Background work: a job in `jobs.go` (see [quiver.md](quiver.md)).
