# Quickstart: First Feature

This guide builds a `tasks` feature in a fresh Fletch application: a database table managed by Nock, typed queries, a validated HTML form route, a Crest view, and a module test.

## 1. Create the application

Scaffold a new project with the CLI:

```bash
fletch new myapp
cd myapp
```

A default Fletch application compiles as pure Go with `CGO_ENABLED=0` and requires zero Node tooling. Development runs against an embedded SQLite database at `storage/app.db` with `auto_migrate: true`. Production config in `config/environments/production.yaml` sets `auto_migrate: false` so schema changes run explicitly during deploys.

If a project needs JavaScript bundling or an import map, pass `--js esbuild|importmap|vite` and `--pm npm|pnpm|bun` when running `fletch new`. See [Assets & Images](assets-and-images.md) for frontend pipeline options.

`fletch new` creates the modular monolith layout:

```text
myapp/
  main.go                # calls bootstrap.App().Main(context.Background())
  bootstrap/
    app.go               # wires config, database, and app.Mount(...)
    assets.go            # asset embedding and manifest wiring
    storage.go           # storage backend setup
  config/                # base YAML and config/environments/*.yaml
  modules/
    home/                # starter vertical slice
  ui/
    layouts/
      app.crest          # shared HTML page layout
    components/          # shared Crest primitives
    partials/            # shared fragments (nav, header, flash)
  database/
    migrations/          # SQL migrations and snapshot.json
  resources/             # source CSS and JS
  public/                # static files served as-is
  storage/               # local SQLite file (storage/app.db) and uploads
  tests/                 # cross-module integration tests
```

## 2. Scaffold the tasks module

Generate a vertical slice for tasks:

```bash
fletch make module tasks
```

This creates `modules/tasks/` with `module.go`, `routes.go`, `handlers.go`, `service.go`, `schema.go`, `views/`, and `module_test.go`. Larger domains can also place table definitions inside a `modules/tasks/schema/` sub-package.

Mount the module in `bootstrap/app.go`:

```go
package bootstrap

import (
	"github.com/fletchhq/fletch"
	"myapp/modules/home"
	"myapp/modules/tasks"
)

func App() *fletch.App {
	// ...config and database setup...
	app := fletch.New(
		// ...options...
	)

	if err := app.Mount(
		home.New(),
		tasks.New(db),
	); err != nil {
		panic(err)
	}

	return app
}
```

Any directory under `modules/` that is left unmounted triggers diagnostic `W0512` when you run `fletch check`.

## 3. Define the table schema

Declare the `tasks` table in `modules/tasks/schema.go` using `nock/schema`:

```go
package tasks

import "github.com/fletchhq/fletch/nock/schema"

var Tables = []*schema.TableDef{
	schema.Table("tasks",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Col("title").Text().NotNull(),
		schema.Col("done").Bool().NotNull().Default("false"),
		schema.Timestamps(),
	),
}
```

`schema.Timestamps()` adds `created_at` and `updated_at` columns.

## 4. Generate migrations and typed query code

Diff the Go schema declarations across `modules/*/schema.go` (and `modules/*/schema/`) against `database/migrations/snapshot.json` to write a timestamped SQL migration:

```bash
fletch db generate create_tasks
```

The generated file under `database/migrations/` uses `-- +fletch up` and `-- +fletch down` sections so you can inspect or edit the SQL before applying it.

Apply the migration and generate the Go query helpers, Crest template code, and router binders:

```bash
fletch db migrate
fletch gen
```

In development, `fletch dev` also runs pending migrations automatically when `auto_migrate: true`.

`fletch gen` writes three kinds of generated code:
- `modules/tasks/schema_gen.go` containing `Tasks` (table and typed column descriptors), `TasksRow`, `NewTasks`, and `TasksPatch`.
- `*_crest.go` compiled templates next to your `.crest` files.
- Typed router binders for your handler input structs.

## 5. Query the database in service.go

Use the generated `Tasks` table descriptor in `modules/tasks/service.go`:

```go
package tasks

import (
	"context"

	"github.com/fletchhq/fletch/nock"
)

type Service struct {
	db nock.DB
}

func NewService(db nock.DB) *Service {
	return &Service{db: db}
}

func (s *Service) List(ctx context.Context) ([]TasksRow, error) {
	return nock.All[TasksRow](ctx, s.db,
		nock.Select(Tasks.AllColumns()...).
			From(Tasks).
			OrderBy(Tasks.ID.Desc()),
	)
}

func (s *Service) Create(ctx context.Context, title string) error {
	_, err := nock.Exec(ctx, s.db,
		nock.Insert(Tasks).
			Values(Tasks.Title.Set(title)),
	)
	return err
}
```

Column types are checked at compile time: passing a non-string to `Tasks.Title.Set(...)` fails `go build`.

## 6. Wire typed page and form routes

Register the page and form routes in `modules/tasks/routes.go`:

```go
package tasks

import "github.com/fletchhq/fletch/router"

func registerRoutes(r *router.Router, h *Handlers) {
	router.GetPage(r, "/tasks", h.Index)
	router.PostForm(r, "/tasks", h.Create)
}
```

Define the input structs and handlers in `modules/tasks/handlers.go`. Embedding `fletch.Public` marks a route as intentionally unauthenticated (otherwise implement `Authorize(ctx context.Context) error` on the input struct). Embedding `router.FormErrors` tells the router to collect binding and validation errors onto the input struct instead of aborting before your handler runs.

```go
package tasks

import (
	"context"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"
	"myapp/modules/tasks/views"
)

type Handlers struct {
	svc *Service
}

type ListTasksInput struct {
	fletch.Public
}

type CreateTaskInput struct {
	fletch.Public
	router.FormErrors
	Title string `form:"title,trim" validate:"required"`
}

func (h *Handlers) Index(ctx context.Context, _ ListTasksInput) (*router.PageResult, error) {
	list, err := h.svc.List(ctx)
	if err != nil {
		return nil, err
	}
	return router.Page(views.Index{Tasks: toTaskItems(list)}), nil
}

func (h *Handlers) Create(ctx context.Context, in CreateTaskInput) (*router.PageResult, error) {
	if !in.Valid() {
		list, err := h.svc.List(ctx)
		if err != nil {
			return nil, err
		}
		return router.Page(views.Index{
			Tasks:  toTaskItems(list),
			Title:  in.Title,
			Errors: in.FormErrors,
		}), nil
	}

	if err := h.svc.Create(ctx, in.Title); err != nil {
		return nil, err
	}
	return router.SeeOther("/tasks"), nil
}

func toTaskItems(rows []TasksRow) []views.TaskItem {
	items := make([]views.TaskItem, len(rows))
	for i, r := range rows {
		items[i] = views.TaskItem{ID: r.ID, Title: r.Title}
	}
	return items
}
```

When `!in.Valid()` and `Create` returns `router.Page(...)` without an explicit status code, the router responds with `422 Unprocessable Entity` and `Cache-Control: no-store`. On success, `router.SeeOther("/tasks")` returns a `303 See Other` redirect.

## 7. Render the Crest view

Define the view props struct in `modules/tasks/views/index.go` (importing `myapp/ui/layouts` so `<layouts.App>` resolves):

```go
package views

import (
	"github.com/fletchhq/fletch/router"
	_ "myapp/ui/layouts"
)

type TaskItem struct {
	ID    int64
	Title string
}

type Index struct {
	Tasks  []TaskItem
	Title  string
	Errors router.FormErrors
}
```

Then write `modules/tasks/views/index.crest` using the shared layout from `ui/layouts/app.crest`, a keyed `{for ...}` loop, and `<f:csrf />` inside the form:

```html
<layouts.App title="Tasks">
  <main>
    <h1>Tasks</h1>

    <form method="post" action="/tasks">
      <f:csrf />
      <label for="title">New task</label>
      <input id="title" name="title" type="text" value={i.Title} />
      {if err := i.Errors.FieldError("title"); err != ""}
        <p class="error">{err}</p>
      {/if}
      <button type="submit">Add task</button>
    </form>

    <ul>
      {for _, t := range i.Tasks key t.ID}
        <li>{t.Title}</li>
      {/for}
    </ul>
  </main>
</layouts.App>
```

Re-run `fletch gen` whenever you add or edit `.crest` templates or route input structs outside `fletch dev`.

## 8. Write a module test

Add a test in `modules/tasks/module_test.go` to verify validation and task creation against a test database:

```go
package tasks_test

import (
	"context"
	"testing"

	"myapp/modules/tasks"
)

func TestServiceCreateAndList(t *testing.T) {
	db := openTestDB(t)
	svc := tasks.NewService(db)

	if err := svc.Create(context.Background(), "Write docs"); err != nil {
		t.Fatalf("create task: %v", err)
	}

	got, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	if len(got) != 1 || got[0].Title != "Write docs" {
		t.Fatalf("unexpected tasks: %+v", got)
	}
}
```

## 9. Verify and run locally

Run static analysis and the test suite:

```bash
fletch check
go test ./...
```

`fletch check` validates your application before runtime:

| Codes | What is checked |
| :--- | :--- |
| `W0101–W0104` | Route definitions, duplicate paths, and handler signatures |
| `W0201` | Authorization coverage (every route declares `fletch.Public` or `Authorize`) |
| `W0401` | Missing or broken asset references |
| `W0510–W0515` | Module imports, table ownership, mounted modules, schema drift, and OpenAPI staleness |

Start the development server:

```bash
fletch dev
```

Your application runs at `http://127.0.0.1:3000`. The built-in dev dashboard starts on `http://127.0.0.1:4000` with live request traces, database inspection, jobs, mail preview, and logs.
