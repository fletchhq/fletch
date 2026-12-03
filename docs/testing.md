# Testing

`fletch/testkit` runs an app in process: no port, no Docker, no Node. Each test gets its own app with in-memory fakes and a virtual clock.

## A test app

```go
tk := testkit.New(t,
	testkit.WithRoutes(routes),
	testkit.WithMigrations(os.DirFS("../database/migrations")),
	testkit.WithClockStart(time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)),
)
```

`tk` exposes the fakes: `tk.DB` (a private in-memory SQLite cloned from the migrated template), `tk.Mail`, `tk.Storage`, `tk.Cache`, `tk.PubSub`, `tk.Quiver`, `tk.Sessions`, `tk.Images`, and `tk.Clock`.

## HTTP

```go
res := tk.Get("/api/v1/boards/1/tasks")
res = tk.PostJSON("/api/v1/tasks", map[string]any{"title": "Write ADR"})
res = tk.PostForm("/login", map[string]string{"email": "a@b.c"})
```

## Live pages

```go
lv := tk.Live("/counter")
lv.Click(`button`)
lv.Fill("title", "Ship it")
lv.Submit(`form`, map[string]string{"title": "Ship it"})
lv.Expect().Text("Count: 1")
lv.Expect().Signal("open", false)
```

The driver joins through the real WebSocket path and applies real diffs to an in-memory DOM. `LastDiff`, `Reconnect`, and `Recovery` test reconnects.

## Time and jobs

`tk.Clock.Advance(d)` moves time for the cache, queue, and sessions; `tk.Jobs.RunDue(ctx)` runs due jobs on the test goroutine. Never sleep in tests.

## Before calling a change done

```sh
go test ./...
fletch check --json
```
