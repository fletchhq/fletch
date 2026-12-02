# Data and migrations

Fletch apps use `database/sql`. SQLite (pure Go, `modernc.org/sqlite`) is the default; Postgres works through pgx.

## Opening a database

```go
db, err := sqlite.Open("data/app.db") // github.com/fletchhq/fletch/data/sqlite
app := fletch.New(fletch.WithDB(db.DB))
```

`sqlite.Open` turns on foreign keys, a busy timeout, and WAL. Handlers and Live actions get the database with `fletch.DB(ctx)`.

## Schema and migrations

- `db/schema.sql` is the desired state, managed with Atlas.
- `fletch db diff <name>` runs `atlas migrate diff <name> --env dev` and writes a migration to `db/migrations/`. Review it; Fletch never applies a diff on its own.
- `fletch db migrate` applies `db/migrations/*.sql` in file-name order, each in a transaction, recorded in `fletch_schema_migrations`. It needs no external tool on SQLite: `--dsn data/app.db --dir db/migrations` are the defaults.
- `fletch db migrate --atlas --env prod` uses `atlas migrate apply` instead.
- Never edit an applied migration; write a new one.

## Models

Bob generates typed query code into `db/models/`. When `bobgen.yaml` exists, `fletch gen` runs `bobgen-sqlite` (or `bobgen-psql` when the config has a `psql:` section). The output is committed.

## Read-only queries

`data.ReadOnlyTx` runs a function in a read-only transaction (`PRAGMA query_only` on SQLite, `SET TRANSACTION READ ONLY` on Postgres). The `query` tool uses it against the dev database, capped at 200 rows.

## Inspecting

- `fletch inspect schema --json` lists tables, columns, foreign keys, and indexes parsed from `db/schema.sql`.
- Missing tools give a clear error with an install hint: Atlas from atlasgo.io, Bob with `go install github.com/stephenafamo/bob/gen/bobgen-sqlite@latest`.
