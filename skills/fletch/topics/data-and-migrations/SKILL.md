---
name: data-and-migrations
description: "Use when changing the database schema, writing migrations, querying data, or soft-deleting rows."
---

# Data and migrations

Read when a change touches `schema.go`, a migration, a query, or deletion of rows.

## Rules

- Each module declares its tables in `modules/<name>/schema.go` with the Nock schema DSL (shared ones in `database/schema.go`). Run `fletch db generate <name>` to diff them against `database/migrations/snapshot.json` and write a migration, then `fletch gen` to refresh `schema_gen.go`. Never edit an applied migration.
- Hand-written SQL (extensions, triggers, backfills) goes in `fletch make migration <name> --sql`; `db generate` never touches it. Each file has `-- +fletch up` and `-- +fletch down` sections.
- `fletch db migrate|rollback|status|fresh|seed` run the built-in migrator on SQLite and Postgres (`--dsn`, else `DATABASE_URL`, else `storage/app.db`); no external tool.
- Query with the typed builder over the `schema_gen.go` columns: `nock.Select`, `nock.Insert`, `nock.Update`, `nock.Delete`, `nock.All[T]`, `nock.One[T]`; `nock.Raw` is the escape hatch. Load relations with `nock.Preload`, never in a loop.
- Match errors with `errors.Is` against `nock.ErrNotFound`, `nock.ErrUniqueViolation`, and `nock.ErrForeignKey`.
- `modules/<name>/schema_gen.go` is generated and committed; `fletch check` reports W0513 when the schema and the snapshot differ.
- Use the `query` tool for read-only checks; it runs in a read-only transaction.

## Soft deletes

- `schema.SoftDeletes()` adds a nullable `deleted_at` (`schema.SoftDeletesColumn(name)` for another name); it is NULL while the row is live.
- A unique column on a soft-deleted table needs `UniquePartialIndex(name, "deleted_at IS NULL", cols...)` so a trashed row does not block a new one.
- Reads pick rows with `nock.TrashScope`: `nock.ActiveOnly` (the zero value), `nock.WithTrashed`, `nock.OnlyTrashed`; apply one with `scope.Where(col)` or `nock.ApplyTrashScope(q, col, scope)`, or use `nock.WhereNotDeleted(col)` and `nock.WhereTrashed(col)`.
- `nock.SoftDelete(t, col, now)` and `nock.Restore(t, col)` start updates that still need a `Where` (the unscoped guard applies); `nock.ForceDelete(t)` deletes for good.
- Every read of a soft-deleted table must say which rows it wants; a plain `nock.Select` also returns trashed rows.

## Tools

- `fletch inspect schema --json`, or schema (MCP server "fletch")
- `fletch inspect query --json`, or query (MCP server "fletch")

## Docs

- `fletch docs show data-and-migrations`
- `fletch docs show nock`

## Done when

- [ ] `fletch db generate` wrote the migration and `fletch gen` refreshed `schema_gen.go`; both are committed.
- [ ] `fletch db migrate` and `fletch db rollback` both run on a scratch database.
- [ ] Queries on soft-deleted tables filter by trash scope, and unique columns there use a partial index.
- [ ] `fletch check --json` reports no W0513.
