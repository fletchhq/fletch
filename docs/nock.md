# Nock Database Toolkit

Nock (`fletch.page/nock`) is Fletch's standalone, pure-Go database toolkit. It combines a declarative Go schema DSL, an offline SQL migration generator, a built-in migrator for SQLite and Postgres, and a compile-time-typed SQL query builder. Nock has zero upward framework dependencies and can be used outside Fletch in any Go project.

## Declarative Schema DSL (`nock/schema`)

Define tables in Go with `schema.Table(name, parts...)` and `schema.Col(name)`. In a Fletch app, tables live in `modules/<name>/schema.go` or inside a `modules/<name>/schema/` sub-package. Both `fletch db generate` and `fletch gen` parse module schemas via the Go AST without compiling or booting the application.

`fletch check` enforces table ownership boundaries: if another module imports `modules/<other>/schema`, `fletch check` fails with `W0511`.

```go
package billing

import "fletch.page/nock/schema"

var Tables = []*schema.TableDef{
	schema.Table("invoices",
		schema.Col("id").UUID().PrimaryKey(),
		schema.Col("org_id").UUID().NotNull().References("orgs.id").OnDelete("CASCADE"),
		schema.Col("number").VarChar(64).NotNull().Unique(),
		schema.Col("status").Text().NotNull().Default("'draft'").Check("status IN ('draft','open','paid','void')"),
		schema.Col("amount_cents").BigInt().NotNull().Check("amount_cents >= 0"),
		schema.Col("tax_rate").Numeric(5, 4).NotNull().Default("0"),
		schema.Col("metadata").JSONB().Null(),
		schema.Col("issued_at").Timestamptz().Null(),
		schema.Timestamps(),
	).
		Index("org_id", "status").
		UniqueNamed("invoices_org_number_uniq", "org_id", "number").
		PartialIndex("invoices_open_org_idx", "status = 'open'", "org_id"),
}
```

Indexes are methods on the `*schema.TableDef` that `schema.Table` returns. Hold the tables in a list such as `Tables`, as the scaffold does: `fletch gen` writes the `Invoices` table descriptor plus `InvoicesRow`, `InvoicesNew`, and `InvoicesPatch` into `schema_gen.go` in the same package, so a hand-written `var Invoices` would collide with them. To pick a different generated prefix, chain `.GoName("Bill")` on the table.

### Column Types

| Method | SQL Type |
| --- | --- |
| `UUID()` | UUID column (`TEXT` on SQLite, `UUID` on Postgres). |
| `Text()` | Variable-length unbounded text. |
| `VarChar(n)` | Length-constrained character string. |
| `Int()` / `BigInt()` / `SmallInt()` | 32-bit, 64-bit, and 16-bit signed integers. |
| `Bool()` | Boolean column. |
| `Float()` | Double-precision floating point. |
| `Numeric(p, s)` | Exact decimal with precision `p` and scale `s`. |
| `Timestamp()` / `Timestamptz()` | Timestamp without or with time zone. |
| `Date()` | Calendar date. |
| `JSONB()` | Structured JSON column. |
| `Bytes()` | Binary byte slice (`BLOB` / `BYTEA`). |

### Column Modifiers & Table Options

Column modifiers chain directly off `schema.Col(name)`: `PrimaryKey()`, `NotNull()`, `Null()`, `Default(expr)`, `Unique()`, `Check(expr)` (column-level `CHECK` constraint), `References(target)`, and `OnDelete(action)`. `schema.Timestamps()` appends standard `created_at` and `updated_at` columns.

Table-level options configure indexes, constraints, and code generation:

| Option | Behavior |
| --- | --- |
| `Index(cols...)` | Creates a composite or single-column index with an auto-generated name. |
| `Unique(cols...)` | Creates a unique index with an auto-generated name. |
| `IndexNamed(name, cols...)` | Creates an index with an explicit SQL identifier. |
| `UniqueNamed(name, cols...)` | Creates a unique index with an explicit SQL identifier. |
| `PartialIndex(name, whereExpr, cols...)` | Creates a filtered index matching `whereExpr`. |
| `UniquePartialIndex(name, whereExpr, cols...)` | Creates a unique filtered index matching `whereExpr`. |
| `Table.GoName(name)` | Overrides the generated Go struct and table identifier when the SQL table name is irregular or awkward. |

```go
var TaxData = schema.Table("tax_data",
	schema.Col("id").UUID().PrimaryKey(),
).GoName("TaxDatum")
```

## Migrations (`nock/migrate` & CLI)

Nock ships a pure-Go offline schema differ and migration runner with no external Atlas or Goose binary required.

### Generating Migrations

Run `fletch db generate` whenever you add or edit a table in `modules/*/schema.go` or `modules/*/schema/`:

```bash
fletch db generate add_invoices --dialect postgres
fletch db generate rename_invoice_num --rename invoices.num:number
fletch db generate --dry-run --json
```

`fletch db generate [name] [--dialect sqlite|postgres] [--rename table.old:new] [--dry-run] [--json]` parses all module schemas, topologically sorts cross-module foreign keys so referenced tables are created first, diffs against `database/migrations/snapshot.json`, and writes a timestamped SQL file into `database/migrations/` containing `-- +fletch up` and `-- +fletch down` sections.

For Postgres extensions, custom triggers, views, or data backfills that sit outside table definitions, scaffold a manual migration:

```bash
fletch make migration enable_pg_trgm --sql
```

### Running Migrations from the CLI

```bash
fletch db migrate [--dsn ...] [--json]
fletch db rollback [--dsn ...] [--json]
fletch db status [--dsn ...] [--json]
fletch db fresh [--dsn ...] [--json]
fletch db seed [--dsn ...] [--json]
```

The migrator acquires an advisory lock on Postgres (or transaction lock on SQLite) before applying files and stores a SHA-256 checksum per migration to detect edited history.

### Programmatic Migrator (`nock/migrate`)

Run migrations directly from Go code or test suites with `migrate.New`:

```go
m := migrate.New(
	db.Database, // the *nock.Database inside a *sqlite.DB or *postgres.DB
	migrationsFS,
	migrate.WithTable("schema_migrations"),
	migrate.WithLockKey(4242),
)

applied, err := m.Up(ctx)
if err != nil {
	return err
}
```

The migrator exposes `Up`, `Down`, `Status`, `Fresh`, and `Seed`. `Up` returns the migrations it applied. Nock computes SHA-256 over the full file bytes, including comments, the down block and every newline. Even changing line endings can set `Drift` in `Status`. If `errors.Is(err, migrate.ErrChecksumDrift)` after `Up`, restore the applied file from version control and put the change in a new migration. `migrate.WithAllowDrift()` bypasses the check. It doesn't repair history.

## Opening Databases

### SQLite (`nock/sqlite`)

```go
db, err := sqlite.Open("file:app.db?_pragma=busy_timeout(5000)")
```

In tests, use `sqlite.Memory(t)` for an isolated in-memory database tied to `t.Cleanup`, or `sqlite.NewTemplate(ctx, migrations)` to migrate once and clone fast per-test SQLite instances.

For concurrency and race tests, open `sqlite.Open(filepath.Join(t.TempDir(), "test.db"))` and close the adapter at cleanup. `sqlite.Open(":memory:")` and `sqlite.Open("")` each give the pool a private name, but connections within that pool share a cache with `read_uncommitted` enabled. A concurrent reader can see a write that later rolls back.

### Postgres (`nock/postgres`)

`postgres.Open` wraps a native `pgx/v5` pool with production options and optional read replicas:

```go
db, err := postgres.Open(
	ctx,
	cfg.Database.URL,
	postgres.WithMaxConns(25),
	postgres.WithMinConns(5),
	postgres.WithMaxConnLifetime(30*time.Minute),
	postgres.WithAcquireTimeout(5*time.Second),
	postgres.WithStatementTimeout(10*time.Second),
	postgres.WithReplica(cfg.Database.ReplicaURL),
	postgres.WithObserver(queryObserver),
	postgres.WithTxHook(txHook),
)
```

Use `postgres.SetLocal` inside a transaction to set transaction-scoped Postgres GUCs (such as row-level security tenant IDs), and `postgres.StatementTimeout` to tighten timeouts for specific queries.

When read replicas are configured, call `nock.OnPrimary(ctx)` to force a read query onto the primary database (for example, immediately after a write to avoid replication lag).

If you already hold a `*sql.DB` managed by another library, adapt it with `nock.Wrap`.

## Compile-Time-Typed Query Builder

Run `fletch gen` to generate `schema_gen.go` alongside each module's schema. The generated code exposes typed table descriptors, column fields, row structs, and `New` / `Patch` input types without reflection.

### Select, Joins, CTEs, and Mutations

Builders describe a query; the package-level generic functions run it. `nock.All[T]` returns every row, `nock.One[T]` returns one row or `nock.ErrNotFound`, `nock.Scalar[T]` returns a single value, and `nock.Exec` runs a statement and returns its `sql.Result`. Each takes any `nock.Executor`: a database or a transaction.

```go
q := nock.Select(Invoices.AllColumns()...).
	From(Invoices).
	LeftJoin(Orgs, Invoices.OrgID.EqCol(Orgs.ID)).
	Where(
		Invoices.Status.Eq("open"),
		nock.When(filterOrg != "", Invoices.OrgID.Eq(filterOrg)),
	).
	OrderBy(Invoices.CreatedAt.Desc()).
	Limit(50).
	Offset(0)

rows, err := nock.All[InvoicesRow](ctx, db, q)
```

The builder supports these statements and clauses. For SQL outside this list (window functions, `UNION`, vendor-specific syntax), write it with `nock.Raw`, which is also a query on its own:

- Queries and CTEs: `nock.Select`, `With` (CTEs), `Join`, `LeftJoin`, `RightJoin`, `Where`, `GroupBy`, `Having`, `OrderBy`, `Limit`, `Offset`, `ForUpdate`, `SkipLocked`.
- Mutations: `nock.Insert`, `Update`, `Delete`, `Returning`, `OnConflict`.
- Conditional and raw expressions: `nock.When(cond, expr)` (omits the predicate when `cond` is false), `colA.EqCol(colB)` for column-to-column comparisons, `nock.Raw(sql, args...)`.
- Inspection: `sql, args, err := q.ToSQL(dialect)` renders the parameterized SQL string and argument slice for `nock.SQLite` or `nock.Postgres` (`db.Dialect()` returns the one in use).

### Unscoped Mutation Guard

Running `Update` or `Delete` without a `Where` clause fails immediately with `nock.ErrUnscopedMutation` before touching the database. When a table-wide mutation is genuinely intended, opt in explicitly with `.AllowUnscoped()`.

### PATCH Updates with `Optional[T]`

Partial updates need three states per field: omitted (do not touch the column), explicit SQL `NULL`, or a concrete value. Nock's `Optional[T]` encodes all three states cleanly:

```go
type PatchInvoice struct {
	Status   nock.Optional[string]
	IssuedAt nock.Optional[time.Time]
}

patch := PatchInvoice{
	Status:   nock.Some("void"),
	IssuedAt: nock.Null[time.Time](),
}

_, err := nock.Exec(ctx, db, nock.Update(Invoices).
	Set(
		Invoices.Status.SetOptional(patch.Status),
		Invoices.IssuedAt.SetOptional(patch.IssuedAt),
	).
	Where(Invoices.ID.Eq(id)))
```

Unset `Optional[T]` fields produce no SQL assignment. `nock.Some(v)` sets the column to `v`, and `nock.Null[T]()` sets it to `NULL`. The generated `InvoicesPatch` type has an `Optional[T]` field per column, so `nock.Update(Invoices).Patch(p)` applies one directly.

### Counts & Aggregates

Build aggregate queries or derive a count query directly from an existing `Select`:

```go
q := nock.Select(Invoices.AllColumns()...).
	From(Invoices).
	Where(Invoices.OrgID.Eq(orgID))

total, err := nock.Count(ctx, db, q)
countSQL, args, err := q.CountQuery().ToSQL(db.Dialect())
```

Aggregate expression builders include `nock.CountAll()`, `nock.CountCol(e)`, `nock.CountDistinct(e)`, `nock.Sum(e)`, `nock.Avg(e)`, `nock.Min(e)`, `nock.Max(e)`, and `nock.Coalesce(es...)`.

### Safe LIKE, Prefix, and Contains Matching

Raw `Like` and `ILike` pass patterns directly to SQL and do not escape `%` or `_` characters in user input. Whenever matching user-supplied search text, use the escaping helpers instead:

| Method / Function | Behavior |
| --- | --- |
| `nock.EscapeLike(s)` | Escapes `%`, `_`, and the escape character in `s`. |
| `col.Contains(s)` / `col.ContainsFold(s)` | Escaped substring match (case-sensitive / case-insensitive). |
| `col.HasPrefix(s)` / `col.HasPrefixFold(s)` | Escaped prefix match (case-sensitive / case-insensitive). |
| `col.HasSuffix(s)` / `col.HasSuffixFold(s)` | Escaped suffix match (case-sensitive / case-insensitive). |

```go
q := nock.Select(Invoices.AllColumns()...).
	From(Invoices).
	Where(Invoices.Number.ContainsFold(searchQuery))
```

### Pagination & Safe Sorting

`nock.Paginate[T](ctx, ex, q, page, perPage)` executes the count query and paged fetch, returning `PageResult[T]` containing `Items` and `PageMeta`. You can also apply `q.Page(page, perPage)` directly or normalize bounds manually with `nock.ClampPage` and `nock.NewPageMeta`.

Map untrusted query-string sort parameters to explicit column expressions using `nock.SortMap`:

```go
var invoiceSort = nock.SortMap{
	"newest": Invoices.CreatedAt.Desc(),
	"oldest": Invoices.CreatedAt.Asc(),
	"amount": Invoices.AmountCents.Desc(),
}

q := nock.Select(Invoices.AllColumns()...).
	From(Invoices).
	OrderBy(invoiceSort.Orders(r.URL.Query().Get("sort"), Invoices.CreatedAt.Desc())...)

res, err := nock.Paginate[InvoicesRow](ctx, db, q, page, 25)
```

`Orders(param, fallback...)` ignores unknown sort keys and applies the fallback ordering, preventing arbitrary column injection.

### SQLite Timestamps

SQLite stores timestamps as `TEXT` (often RFC3339 strings), while Postgres returns native `time.Time` values for `timestamptz`. Use `nock.Time`, `nock.NullTime`, and `nock.ScanTime` so the same row scanning code works identically across both dialects.

### Explicit Preloading

Nock never triggers lazy queries during field access. Load related records in a bounded number of batch queries with `nock.Preload`:

```go
err := nock.Preload(
	ctx,
	db,
	invoices,
	nock.BelongsTo(/* org relation */),
	nock.HasMany(/* line items relation */),
)
```

### Transactions & Sentinel Errors

Wrap multi-statement writes in `nock.Tx` and consistent multi-query reads in `nock.ReadOnlyTx`:

```go
err := nock.Tx(ctx, db, func(tx nock.Executor) error {
	if _, err := nock.Exec(ctx, tx, nock.Insert(Invoices).Row(inv)); err != nil { // inv is an InvoicesNew
		return err
	}
	return nil
})
```

### Working with `database/sql`

Pass the adapter to `fletch.WithNock(db)` for migration commands and query inspection. `db.StdDB()` lends you the primary pool. Close the owning adapter once, not the borrowed pool.

```go
func (d *Database) StdDB() *sql.DB
func (d *Database) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Transaction, error)
func (t *Transaction) StdTx() *sql.Tx
func WrapTx(tx *sql.Tx, d Dialect, opts ...Option) *Transaction
```

If a begin hook sets the tenant for row-level security, start with `db.BeginTx(ctx, nil)`. Pass `tx.StdTx()` to libraries that require a raw transaction. `db.StdDB().BeginTx(ctx, nil)` returns a raw `*sql.Tx` instead. Direct pool calls bypass Nock's error mapping, replica routing and begin hooks.

Use `nock.WrapTx` when another caller already owns a raw transaction. Supply the driver's error mapper for sentinel errors. Wrapping cannot run begin hooks retroactively. Both handles control the same transaction, so only the owner should defer rollback and check the result of commit. Use the transaction for every statement, never the pool. Close rows and check `rows.Err()` before committing. Don't share a transaction across workers.

See [Transactional outbox](jobs-and-schedule.md#transactional-outbox) for a two-write example.

### Sentinel errors

Database driver errors are normalized to package-level sentinels so calling code can check them with `errors.Is`:

| Error | Condition |
| --- | --- |
| `nock.ErrNotFound` | Single-row query returned zero rows. |
| `nock.ErrUniqueViolation` | Insert or update violated a `UNIQUE` or primary key constraint. |
| `nock.ErrForeignKey` | Insert, update, or delete violated a foreign key constraint. |
| `nock.ErrUnscopedMutation` | `Update` or `Delete` was executed without `Where` or `.AllowUnscoped()`. |

## Soft Deletes

Nock supports soft deletes through explicit schema columns and query helpers. There are no hidden global ORM scopes that silently rewrite your queries.

### Schema Definition

Add a nullable `deleted_at TIMESTAMPTZ` column in your `nock/schema` table definition with `schema.SoftDeletes()`, or pick a custom column name with `schema.SoftDeletesColumn("archived_at")`:

```go
var Users = schema.Table("users",
	// ...other columns...
	schema.SoftDeletes(),
).UniquePartialIndex("users_email_active_uq", "deleted_at IS NULL", "email")
```

`nock/diff` and `fletch db generate` recognize both helpers automatically when generating migrations.

Use `UniquePartialIndex(..., "deleted_at IS NULL", ...)` for columns like `email` or `slug` that should remain unique among active rows while allowing a soft-deleted value to be reused. This emits compatible partial unique indexes on both SQLite and Postgres.

### Querying and Filtering

Filter active or trashed rows explicitly with `nock.WhereNotDeleted(col)` and `nock.WhereTrashed(col)`, or pass a `nock.TrashScope` when a caller (such as an admin filter) controls visibility:

```go
// Scope values: nock.ActiveOnly, nock.WithTrashed, nock.OnlyTrashed
cond := scope.Where(users.DeletedAt)
```

`scope.Where(col)` produces the appropriate `deleted_at IS NULL` / `deleted_at IS NOT NULL` / no-op condition for the chosen `nock.TrashScope`.

### Soft-Delete, Restore, and Force-Delete Mutations

Nock provides dedicated mutation builders for the soft-delete lifecycle:

```go
// Mark matching rows deleted at a given timestamp.
nock.SoftDelete(users.Table, users.DeletedAt, time.Now().UTC()).Where(...)

// Clear deleted_at on matching rows.
nock.Restore(users.Table, users.DeletedAt).Where(...)

// Permanently remove matching rows.
nock.ForceDelete(users.Table).Where(...)
```

`nock.SoftDelete` enforces the same `ErrUnscopedMutation` safety guard as `Update` and `Delete`, rejecting calls that omit a `Where` clause.

## Vector Columns and Custom Indexes

`nock/schema` supports fixed-dimension vector columns and backend-specific index methods:

- `ColumnDef.Vector(dim int)`: declares a vector column of dimension `dim`. On Postgres this emits `vector(dim)`; on SQLite it emits a `BLOB` storing little-endian `float32` values.
- `TableDef.IndexUsing(name, method, opclass string, cols ...string)`: declares an index with an explicit access method and operator class, for example:

```go
IndexUsing("docs_embedding_idx", "hnsw", "vector_cosine_ops", "embedding")
```

Migration generation handles dialect differences automatically:

- **Postgres**: emits `CREATE EXTENSION IF NOT EXISTS vector` once and generates `CREATE INDEX ... USING <method> (<col> <opclass>)`.
- **SQLite**: skips the `IndexUsing` statement (the column remains a `BLOB` for exact in-process cosine scans).

If you want a ready-made `aikit.VectorStore` on Nock without hand-rolling a table, use `ainock.Vectors(db, dim)` along with `ainock.VectorTable(dim)`, `ainock.VectorSQL(dialect, dim)` (returns `up, down, err`), or `ainock.CreateVectorTable(ctx, db, dim)` from `fletch.page/aikit/nock`.
