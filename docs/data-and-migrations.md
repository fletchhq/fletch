# Data and migrations

Fletch's data layer is Nock (`github.com/fletchhq/fletch/nock`): a declarative Go schema, an offline differ that writes SQL migrations, a built-in migrator, and a typed query builder. It is a toolkit, not an ORM, and it works without the rest of Fletch. SQLite is pure Go (`modernc.org/sqlite`, `nock/sqlite`); Postgres uses a native pgx v5 pool (`nock/postgres`). No Atlas, Goose, or Bob binary is needed.

## The flow

1. Declare tables in `modules/<domain>/schema/schema.go` (or `modules/<domain>/schema.go`; see [Module schemas](modules.md#module-schemas)).
2. `fletch db generate [name]` diffs them against `database/migrations/snapshot.json` and writes a timestamped migration.
3. `fletch db migrate` applies it.
4. `fletch gen` writes `schema_gen.go` next to the schema: typed rows, inputs, and columns.
5. Query through the module's `store.go` with `nock.Select`, `nock.Insert`, and the rest.

## Declaring a schema

```go
package schema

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

`Index(cols...)` names its index `<table>_<cols>_idx` and `Unique(cols...)` names it `<table>_<cols>_key`. To adopt an index that already has another name, or to make a unique index over part of the table, name it yourself:

```go
schema.Table("users", ...).
	IndexNamed("users_stripe_id_index", "stripe_id").
	UniqueNamed("users_email_unique", "email").
	UniquePartialIndex("users_live_email_key", "deleted_at IS NULL", "email")
```

`UniquePartialIndex` writes `CREATE UNIQUE INDEX ... WHERE ...` on both SQLite and Postgres. Index names are shared by every table in a database, so the parser rejects a name declared twice. Renaming an index, or changing its columns, uniqueness, or `WHERE`, generates a `DROP INDEX` and a `CREATE INDEX`.

### Go names

`fletch gen` names a table's generated code after the table: `nearby_homes` gets the variable `NearbyHomes` and the types `NearbyHomesRow`, `NearbyHomesNew`, `NearbyHomesPatch`, and `NearbyHomesTable`. When one of those names is already taken in the module's package (by any file except `schema_gen.go`), `fletch gen` fails, naming the generated identifier, the file that declares the other one, and the fix. Rename your declaration, or give the table another Go name:

```go
schema.Table("nearby_homes", ...).GoName("NearbyHomeRecords")
```

`GoName(name)` replaces the table-derived prefix of every package-level name `fletch gen` writes for the table: the variable is `name`, the types are `nameRow`, `nameNew`, `namePatch`, and `nameTable`, and its relations and loaders start with `name`. Row field names, SQL, and the migration snapshot are unchanged, so changing `GoName` never produces a migration. It must be an exported Go identifier.

## fletch db

| Command | Does |
| --- | --- |
| `fletch db generate [name] [--dialect sqlite\|postgres] [--rename table.old:new]... [--non-interactive] [--dry-run] [--json]` | Parses every `modules/*/schema/schema.go` and `modules/*/schema.go` (and an optional `database/schema.go`) by Go AST, diffs it against `database/migrations/snapshot.json`, writes `database/migrations/<timestamp>_<name>.sql` and updates the snapshot. A dropped column plus an added one that looks like a rename asks first; `--rename` answers it and `--non-interactive` never asks. `--dry-run` prints the SQL and writes nothing. The dialect defaults from `DATABASE_URL`, else SQLite. |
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
- Runners: `nock.All`, `nock.One`, `nock.Scalar` for any struct with `db` tags, `nock.Exec`, and `nock.Tx` / `nock.ReadOnlyTx` for transactions. `nock.WrapTx(tx, dialect, opts...)` adopts a `*sql.Tx` begun elsewhere; pass `nock.WithErrorMapper(sqlite.NormalizeError)` (or the Postgres one) to keep the sentinel errors.
- Aggregates: `nock.CountAll()`, `CountCol(e)`, `CountDistinct(e)`, `Sum`, `Avg`, `Min`, `Max`, and `Coalesce(e, 0)`. `nock.Count(ctx, db, q)` counts the rows any select yields, dropping its `ORDER BY`, `LIMIT`, and `OFFSET`; a `DISTINCT` or `GROUP BY` query is counted as a subquery. `q.CountQuery()` returns that statement.
- Times from aggregates: SQLite returns `MIN(created_at)` and other expressions as text. `nock.Scalar[time.Time]`, `*time.Time`, struct fields of those types, and `nock.Time` / `nock.NullTime` read that text (SQLite's layout, RFC 3339, or Go's `Time.String`). For plain `database/sql`, `data.Time` and `data.NullTime` do the same.
- Text search: `Col.Contains(s)`, `HasPrefix(s)`, and `HasSuffix(s)` match `s` literally, with `%`, `_`, and `\` escaped by `nock.EscapeLike` and `ESCAPE '\'` on the statement. `ContainsFold`, `HasPrefixFold`, and `HasSuffixFold` ignore case: `ILIKE` on Postgres, `LOWER(col) LIKE LOWER(?)` on SQLite. SQLite's plain `LIKE` already ignores ASCII case unless `PRAGMA case_sensitive_like` is on. `Like` and `ILike` still take a raw pattern; never build one from user input.
- Pagination: `q.Page(page, perPage)` sets `LIMIT` and `OFFSET` for a 1-based page, after `nock.ClampPage` (page at least 1, `perPage` 20 when below 1 and at most 100). `nock.Paginate[T](ctx, db, q, page, perPage)` returns a `PageResult[T]`: `Items` plus `Page`, `PerPage`, `Total`, `TotalPages`, `HasPrev`, and `HasNext` (JSON `items`, `page`, `per_page`, ...). It runs a count and a select; wrap it in `ReadOnlyTx` when they must agree exactly.
- Sorting from a request: a `nock.SortMap` allow-lists the keys a client may send. `sorts.Orders(c.Query("sort"), Posts.ID.Desc())` reads `-created_at,title` (a leading `-` is descending), skips unknown and repeated keys, and falls back to the given order. Only expressions from the map reach SQL.

```go
var postSorts = nock.SortMap{"created_at": Posts.CreatedAt, "title": Posts.Title}

q := nock.Select(Posts.AllColumns()...).From(Posts).
	Where(nock.When(term != "", Posts.Title.ContainsFold(term))).
	OrderBy(postSorts.Orders(sortParam, Posts.CreatedAt.Desc())...)
page, err := nock.Paginate[PostsRow](ctx, db, q, pageNum, 25)
```
- `Update` and `Delete` without a `Where` return `ErrUnscopedMutation` unless you call `AllowUnscoped()`.
- Relations load only when you ask: `nock.Preload` with `BelongsTo` or `HasMany`, never lazily.
- Errors are normalized across drivers: `nock.ErrNotFound`, `nock.ErrUniqueViolation`, `nock.ErrForeignKey`; test with `errors.Is`. `nock.ErrNotFound` also has a `NotFound() bool` method, and typed routes answer any returned error whose `NotFound()` is true with 404 (see [Routing](routing-and-auth.md)), so a handler can return the error from `nock.One` as it is.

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
