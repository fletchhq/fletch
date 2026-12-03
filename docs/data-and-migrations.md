# Data and migrations

Fletch's data layer is Nock (`github.com/fletchhq/fletch/nock`): a declarative Go schema, an offline differ that writes SQL migrations, a built-in migrator, and a typed query builder. It is a toolkit, not an ORM, and it works without the rest of Fletch. SQLite is pure Go (`modernc.org/sqlite`, `nock/sqlite`); Postgres uses a native pgx v5 pool (`nock/postgres`). No Atlas, Goose, or Bob binary is needed.

## The flow

1. Declare tables in `modules/<domain>/schema.go`.
2. `fletch db generate [name]` diffs them against `database/migrations/snapshot.json` and writes a timestamped migration.
3. `fletch db migrate` applies it.
4. `fletch gen` writes `modules/<domain>/schema_gen.go`: typed rows, inputs, and columns.
5. Query through the module's `store.go` with `nock.Select`, `nock.Insert`, and the rest.

## Declaring a schema

```go
package posts

import "github.com/fletchhq/fletch/nock/schema"

var Tables = []*schema.TableDef{
	schema.Table("posts",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Col("author_id").BigInt().NotNull().References("users.id").OnDelete(schema.Cascade),
		schema.Col("title").VarChar(200).NotNull(),
		schema.Col("status").Text().NotNull().Default("'draft'").Check("status IN ('draft','live')"),
		schema.Timestamps(),
	).Index("author_id").PartialIndex("posts_live", "status = 'live'", "id"),
}
```

Column types are `UUID`, `Text`, `VarChar(n)`, `Int`, `BigInt`, `SmallInt`, `Bool`, `Float`, `Numeric(p, s)`, `Timestamp`, `Timestamptz`, `Date`, `JSONB`, and `Bytes`. Modifiers: `PrimaryKey`, `NotNull`, `Null`, `Default`, `Unique`, `Check`, `References("table.column")`, `OnDelete`. Table-level: `Index`, `Unique` (composite), `PartialIndex`. `Timestamps()` adds `created_at` and `updated_at`. A table belongs to the module whose `schema.go` declares it; foreign keys across modules are allowed and sorted topologically.

## fletch db

| Command | Does |
| --- | --- |
| `fletch db generate [name] [--dialect sqlite\|postgres] [--rename table.old:new]... [--non-interactive] [--dry-run] [--json]` | Parses every `modules/*/schema.go` (and an optional `database/schema.go`) by Go AST, diffs it against `database/migrations/snapshot.json`, writes `database/migrations/<timestamp>_<name>.sql` and updates the snapshot. A dropped column plus an added one that looks like a rename asks first; `--rename` answers it and `--non-interactive` never asks. `--dry-run` prints the SQL and writes nothing. The dialect defaults from `DATABASE_URL`, else SQLite. |
| `fletch db migrate [--dsn <url\|file>] [--json]` | Applies pending migrations in order. |
| `fletch db rollback [--steps N]` | Runs the `down` section of the last N migrations. |
| `fletch db status` | Each migration as applied or pending, with checksum drift. |
| `fletch db fresh [--seed] [--force]` | Drops every table and migrates again, then seeds with `--seed`. It refuses when `APP_ENV=production` unless you pass `--force`. |
| `fletch db seed` | Runs the seeders registered in `database/seeders/`. |

The database is `--dsn`, else `DATABASE_URL`, else the SQLite file `storage/app.db`. Migrations are plain SQL with `-- +fletch up` and `-- +fletch down` sections. The migrator records each with a SHA-256 checksum and refuses to continue when an applied file changed (`ErrChecksumDrift`); Postgres runs hold an advisory lock so two deploys cannot migrate at once. Never edit an applied migration; generate a new one.

Write SQL the differ cannot express (extensions, triggers, backfills) with `fletch make migration <name> --sql`. `fletch db generate` never touches those files. `fletch check` warns (W0513) when `schema.go` declares changes that no migration has.

`fletch new` apps can migrate on start: `database.auto_migrate` in `config/database.yaml`.

## Typed queries

`fletch gen` reads each module's `Tables` and writes `schema_gen.go`: a `<Table>Row` struct with a zero-reflection `ScanRow`, `<Table>New` for inserts, `<Table>Patch` with `nock.Optional[T]` fields for updates, and typed `Col[T]` descriptors on a table value, such as `Notes.ID`.

```go
rows, err := nock.All[NotesRow](ctx, db,
	nock.Select(Notes.AllColumns()...).From(Notes).
		Where(Notes.Body.Like("%go%")).OrderBy(Notes.ID.Desc()).Limit(20))

_, err = nock.Exec(ctx, db, nock.Insert(Notes).Row(NotesNew{Body: "hello"}))

_, err = nock.Exec(ctx, db, nock.Update(Notes).
	Set(NotesPatch{Body: nock.Some("edited")}.Assignments()...).Where(Notes.ID.Eq(id)))
```

- Builders: `Select`, `Insert` (with `OnConflict` upserts and `Returning`), `Update`, `Delete`, and `With` for CTEs; subqueries and `Exists`; `And`, `Or`, `Not`; `When(cond, expr)` adds a condition only when `cond` is true; `Raw` is the escape hatch; `ToSQL` shows the statement.
- Runners: `nock.All`, `nock.One`, `nock.Scalar` for any struct with `db` tags, `nock.Exec`, and `nock.Tx` / `nock.ReadOnlyTx` for transactions.
- `Update` and `Delete` without a `Where` return `ErrUnscopedMutation` unless you call `AllowUnscoped()`.
- Relations load only when you ask: `nock.Preload` with `BelongsTo` or `HasMany`, never lazily.
- Errors are normalized across drivers: `nock.ErrNotFound`, `nock.ErrUniqueViolation`, `nock.ErrForeignKey`; test with `errors.Is`.

## Opening a database

```go
db, err := sqlite.Open("storage/app.db") // github.com/fletchhq/fletch/nock/sqlite
app := fletch.New(fletch.WithDB(db.StdDB()))
```

`sqlite.Open` turns on foreign keys, a busy timeout, and WAL. `sqlite.Memory(t)` is a per-test in-memory database. On Postgres, `postgres.Open(ctx, dsn)` (`nock/postgres`) opens a pgx v5 pool and `.StdDB()` gives the `*sql.DB` view for code that wants `database/sql`. `nock.WithReplica` routes reads to a replica, and `nock.WithObserver` feeds query telemetry, which the dev dashboard's Database panel shows. Handlers and Live actions get the database with `fletch.DB(ctx)`.

## Read-only queries

`nock.ReadOnlyTx` (and `data.ReadOnlyTx` for plain `database/sql`) runs a function in a read-only transaction: `PRAGMA query_only` on SQLite, `SET TRANSACTION READ ONLY` on Postgres. The `query` tool uses it against the dev database, capped at 200 rows.

## Inspecting

- `fletch ax inspect schema --json` lists the tables, columns, foreign keys, and indexes declared by the modules.
- `fletch inspect schema --json` runs the same tool.
