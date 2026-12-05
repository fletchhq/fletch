---
name: testing
description: "Use when writing or running tests for routes, Live pages, jobs, events, mail, or admin panels."
---

# Testing

Read when writing or running tests in a Fletch app.

## Rules

- `testkit.New(t, ...)` builds an in-process app with in-memory fakes and a virtual clock; no port, Docker, or Node. An app that builds its own `*fletch.App` uses `testkit.NewFor(t, func(d testkit.Deps) (*fletch.App, error) {...})` and passes `d.Options()` to `fletch.New`.
- HTTP: `tk.Get`, `tk.PostJSON`, `tk.PostForm`. Live: `tk.Live(path)` then `Click`, `Fill`, `Submit`, and `Expect()`.
- Databases: `testkit.WithMigrations(os.DirFS("../../database/migrations"))` gives each test its own migrated in-memory SQLite as `tk.DB`, and `tk.Nock` for the query builder; build the template once per package with `testkit.NewTemplate` and `testkit.WithTemplate`.
- `quiver.EnqueueTx` works in tests on a `tk.Nock` or `tk.DB` transaction; committed jobs run on the next `tk.Jobs.RunDue(ctx)`.
- Mail lands in `tk.Mail`; storage, cache, pub/sub, and sessions are `tk.Storage`, `tk.Cache`, `tk.PubSub`, and `tk.Sessions`.
- Admin panels: `admintest.New(t, handler).As(user)` drives pages and Live events; `admintest.LeakScan` proves one tenant never sees another's rows.
- Run `go test ./...` and `fletch check --json` before calling a change done.

## Tools

- `fletch inspect check --json`, or check (MCP server "fletch")
- `fletch inspect last_error --json`, or last_error (MCP server "fletch")

## Docs

- `fletch docs show testing`

## Done when

- [ ] Each bug fix has a test that failed before the fix.
- [ ] Tests advance `tk.Clock` instead of sleeping.
- [ ] `go test ./...` and `fletch check --json` pass, with the output captured.
