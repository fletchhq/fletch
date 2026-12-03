package fletch

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fletchhq/fletch/data"
)

const (
	dashRowsDefault  = 50
	dashRowsMax      = 200
	dashQueryRowsMax = 1000
	dashQueryTimeout = 30 * time.Second
	queryHistorySize = 50
)

// dashColumn is one column of a table.
type dashColumn struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Nullable bool    `json:"nullable"`
	Default  *string `json:"default"`
	PK       bool    `json:"pk"`
}

// dashIndex is one index of a table.
type dashIndex struct {
	Name    string   `json:"name"`
	Unique  bool     `json:"unique"`
	Columns []string `json:"columns,omitempty"`
	Def     string   `json:"definition,omitempty"`
}

type dashTable struct {
	Name string `json:"name"`
	Rows *int64 `json:"rows"`
}

// dbDialect is the app database's dialect, or a 404 when it has none or an
// unknown one.
func (d *dashboard) dbDialect(w http.ResponseWriter) (*sql.DB, data.Dialect, bool) {
	db := d.app.db
	if db == nil {
		dashError(w, http.StatusNotFound, "the app has no database; configure fletch.WithDB")
		return nil, "", false
	}
	dialect := data.DialectOf(db)
	if dialect != data.SQLite && dialect != data.Postgres {
		dashError(w, http.StatusNotImplemented, "the database explorer knows SQLite and Postgres, not "+dbDriver(d.app))
		return nil, "", false
	}
	return db, dialect, true
}

// quoteIdent quotes a name for SQLite and Postgres. Callers also check the
// name against the introspected tables and columns.
func quoteIdent(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func tableNames(ctx context.Context, db *sql.DB, dialect data.Dialect) ([]string, error) {
	q := `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`
	if dialect == data.Postgres {
		q = `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' ORDER BY table_name`
	}
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (d *dashboard) database(w http.ResponseWriter, r *http.Request) {
	db, dialect, ok := d.dbDialect(w)
	if !ok {
		return
	}
	ctx := r.Context()
	names, err := tableNames(ctx, db, dialect)
	if err != nil {
		dashError(w, http.StatusInternalServerError, err.Error())
		return
	}
	tables := make([]dashTable, len(names))
	for i, n := range names {
		tables[i].Name = n
		var c int64
		if db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(n)).Scan(&c) == nil {
			tables[i].Rows = &c
		}
	}
	out := map[string]any{
		"dialect": string(dialect),
		"driver":  dbDriver(d.app),
		"tables":  tables,
	}
	for k, v := range d.migrationsPayload(ctx, db) {
		out[k] = v
	}
	writeDashJSON(w, http.StatusOK, out)
}

// migrationsPayload is the migrations part of the database overview.
func (d *dashboard) migrationsPayload(ctx context.Context, db *sql.DB) map[string]any {
	src, hasSrc := d.app.migrationSource()
	if !hasSrc {
		src.dir = nockMigrationsDir
	}
	out := map[string]any{
		"migrations_dir":     src.dir,
		"migrations_engine":  map[bool]string{true: "nock", false: "data"}[src.nock],
		"migrations_present": false,
		"migrations":         []map[string]string{},
	}
	if hasSrc {
		out["migrations_present"] = true
		states, err := src.states(ctx, d.app, db, false)
		if err != nil {
			out["migrations_error"] = err.Error()
		}
		list := make([]map[string]string, len(states))
		for i, s := range states {
			list[i] = map[string]string{"version": s.version, "state": s.state}
		}
		out["migrations"] = list
	}
	return out
}

func (d *dashboard) databaseMigrations(w http.ResponseWriter, r *http.Request) {
	db, _, ok := d.dbDialect(w)
	if !ok {
		return
	}
	writeDashJSON(w, http.StatusOK, d.migrationsPayload(r.Context(), db))
}

func tableColumns(ctx context.Context, db *sql.DB, dialect data.Dialect, table string) ([]dashColumn, error) {
	var cols []dashColumn
	if dialect == data.SQLite {
		rows, err := db.QueryContext(ctx, `SELECT name, type, "notnull", dflt_value, pk FROM pragma_table_info(?)`, table)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var c dashColumn
			var notNull, pk int
			var def sql.NullString
			if err := rows.Scan(&c.Name, &c.Type, &notNull, &def, &pk); err != nil {
				return nil, err
			}
			c.Nullable, c.PK = notNull == 0 && pk == 0, pk > 0
			if def.Valid {
				c.Default = &def.String
			}
			cols = append(cols, c)
		}
		return cols, rows.Err()
	}
	rows, err := db.QueryContext(ctx, `SELECT c.column_name, c.data_type, c.is_nullable = 'YES', c.column_default,
		EXISTS (SELECT 1 FROM information_schema.table_constraints tc
			JOIN information_schema.key_column_usage k ON k.constraint_name = tc.constraint_name AND k.table_schema = tc.table_schema
			WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.table_schema = c.table_schema AND tc.table_name = c.table_name AND k.column_name = c.column_name)
		FROM information_schema.columns c
		WHERE c.table_schema = current_schema() AND c.table_name = $1 ORDER BY c.ordinal_position`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c dashColumn
		var def sql.NullString
		if err := rows.Scan(&c.Name, &c.Type, &c.Nullable, &def, &c.PK); err != nil {
			return nil, err
		}
		if def.Valid {
			c.Default = &def.String
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

func tableIndexes(ctx context.Context, db *sql.DB, dialect data.Dialect, table string) ([]dashIndex, error) {
	var out []dashIndex
	if dialect == data.Postgres {
		rows, err := db.QueryContext(ctx, `SELECT indexname, indexdef, indexdef LIKE 'CREATE UNIQUE%' FROM pg_indexes WHERE schemaname = current_schema() AND tablename = $1 ORDER BY indexname`, table)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var ix dashIndex
			if err := rows.Scan(&ix.Name, &ix.Def, &ix.Unique); err != nil {
				return nil, err
			}
			out = append(out, ix)
		}
		return out, rows.Err()
	}
	rows, err := db.QueryContext(ctx, `SELECT name, "unique" FROM pragma_index_list(?) ORDER BY name`, table)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ix dashIndex
		if err := rows.Scan(&ix.Name, &ix.Unique); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, ix)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for i := range out {
		cr, err := db.QueryContext(ctx, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, out[i].Name)
		if err != nil {
			return nil, err
		}
		for cr.Next() {
			var n sql.NullString
			if err := cr.Scan(&n); err != nil {
				cr.Close()
				return nil, err
			}
			out[i].Columns = append(out[i].Columns, n.String)
		}
		cr.Close()
	}
	return out, nil
}

// databaseTable serves a table's schema and one page of its rows. The table
// and sort column must be names the database itself reports, so no request
// text reaches the SQL except as a bound filter value.
func (d *dashboard) databaseTable(w http.ResponseWriter, r *http.Request) {
	db, dialect, ok := d.dbDialect(w)
	if !ok {
		return
	}
	ctx := r.Context()
	table := r.PathValue("name")
	names, err := tableNames(ctx, db, dialect)
	if err != nil {
		dashError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !slices.Contains(names, table) {
		dashError(w, http.StatusNotFound, "no table "+table)
		return
	}
	cols, err := tableColumns(ctx, db, dialect, table)
	if err != nil {
		dashError(w, http.StatusInternalServerError, err.Error())
		return
	}
	indexes, err := tableIndexes(ctx, db, dialect, table)
	if err != nil {
		dashError(w, http.StatusInternalServerError, err.Error())
		return
	}
	colNames := make([]string, len(cols))
	for i, c := range cols {
		colNames[i] = c.Name
	}

	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(page, 1)
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit <= 0 {
		limit = dashRowsDefault
	}
	limit = min(limit, dashRowsMax)
	sortCol, dir := q.Get("sort"), strings.ToUpper(q.Get("dir"))
	if sortCol != "" && !slices.Contains(colNames, sortCol) {
		dashError(w, http.StatusBadRequest, "no column "+sortCol+" in "+table)
		return
	}
	if dir != "DESC" {
		dir = "ASC"
	}
	filterCol, filter := q.Get("filter_column"), q.Get("filter")
	if filterCol != "" && !slices.Contains(colNames, filterCol) {
		dashError(w, http.StatusBadRequest, "no column "+filterCol+" in "+table)
		return
	}

	where, args := "", []any{}
	if filter != "" {
		like := "LIKE"
		if dialect == data.Postgres {
			like = "ILIKE"
		}
		var conds []string
		for _, c := range colNames {
			if filterCol != "" && c != filterCol {
				continue
			}
			conds = append(conds, "CAST("+quoteIdent(c)+" AS TEXT) "+like+" "+placeholder(dialect, len(args)+1))
			args = append(args, "%"+filter+"%")
		}
		where = " WHERE " + strings.Join(conds, " OR ")
	}
	var total int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(table)+where, args...).Scan(&total); err != nil {
		dashError(w, http.StatusInternalServerError, err.Error())
		return
	}
	query := `SELECT * FROM ` + quoteIdent(table) + where
	if sortCol != "" {
		query += ` ORDER BY ` + quoteIdent(sortCol) + ` ` + dir
	}
	query += fmt.Sprintf(` LIMIT %d OFFSET %d`, limit, (page-1)*limit)
	res, err := runQuery(ctx, db, query, args, dashRowsMax)
	if err != nil {
		dashError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeDashJSON(w, http.StatusOK, map[string]any{
		"table": table, "columns": cols, "indexes": orEmpty(indexes),
		"page": page, "limit": limit, "total": total, "sort": sortCol, "dir": strings.ToLower(dir),
		"filter": filter, "filter_column": filterCol,
		"row_columns": res.Columns, "rows": res.Rows,
	})
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func placeholder(dialect data.Dialect, n int) string {
	if dialect == data.Postgres {
		return "$" + strconv.Itoa(n)
	}
	return "?"
}

// queryResult is the outcome of one SQL statement from the dashboard.
type queryResult struct {
	Columns      []string `json:"columns"`
	Rows         [][]any  `json:"rows"`
	RowsAffected *int64   `json:"rows_affected"`
	Truncated    bool     `json:"truncated"`
}

// runQuery runs a statement that returns rows and reads at most maxRows of
// them.
func runQuery(ctx context.Context, db *sql.DB, query string, args []any, maxRows int) (queryResult, error) {
	res := queryResult{Columns: []string{}, Rows: [][]any{}}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return res, err
	}
	res.Columns = cols
	for rows.Next() {
		if len(res.Rows) == maxRows {
			res.Truncated = true
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return res, err
		}
		for i, v := range vals {
			vals[i] = jsonCell(v)
		}
		res.Rows = append(res.Rows, vals)
	}
	return res, rows.Err()
}

// jsonCell is a scanned value as JSON can show it: text for valid UTF-8
// bytes, {"base64": ...} for binary, RFC 3339 for times.
func jsonCell(v any) any {
	switch x := v.(type) {
	case []byte:
		if utf8.Valid(x) {
			return string(x)
		}
		return map[string]string{"base64": base64.StdEncoding.EncodeToString(x)}
	case time.Time:
		return x.Format(time.RFC3339Nano)
	}
	return v
}

// returnsRows guesses whether a statement returns rows, from its first
// keyword or a RETURNING clause.
func returnsRows(query string) bool {
	q := strings.ToUpper(strings.TrimLeft(query, " \t\r\n("))
	for _, kw := range []string{"SELECT", "WITH", "PRAGMA", "EXPLAIN", "SHOW", "VALUES", "TABLE"} {
		if strings.HasPrefix(q, kw) {
			return true
		}
	}
	return strings.Contains(q, "RETURNING")
}

// queryHistoryEntry is one statement run from the dashboard.
type queryHistoryEntry struct {
	ID           int64     `json:"id"`
	Time         time.Time `json:"time"`
	SQL          string    `json:"sql"`
	DurationMS   float64   `json:"duration_ms"`
	Rows         int       `json:"rows"`
	RowsAffected *int64    `json:"rows_affected"`
	Error        string    `json:"error,omitempty"`
}

func newQueryHistory() *ring[queryHistoryEntry] {
	return &ring[queryHistoryEntry]{size: queryHistorySize}
}

func (d *dashboard) databaseHistory(w http.ResponseWriter, _ *http.Request) {
	writeDashJSON(w, http.StatusOK, map[string]any{"entries": d.queries.list()})
}

// databaseQuery runs one SQL statement, read or write: dev mode only, behind
// the dashboard's CSRF check.
func (d *dashboard) databaseQuery(w http.ResponseWriter, r *http.Request) {
	db, _, ok := d.dbDialect(w)
	if !ok {
		return
	}
	var req struct {
		SQL  string `json:"sql"`
		Args []any  `json:"args"`
	}
	if !readDashJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.SQL) == "" {
		dashError(w, http.StatusBadRequest, `query needs {"sql": "..."}`)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), dashQueryTimeout)
	defer cancel()
	start := time.Now()
	var res queryResult
	var err error
	if returnsRows(req.SQL) {
		res, err = runQuery(ctx, db, req.SQL, req.Args, dashQueryRowsMax)
	} else {
		res = queryResult{Columns: []string{}, Rows: [][]any{}}
		var sr sql.Result
		if sr, err = db.ExecContext(ctx, req.SQL, req.Args...); err == nil {
			if n, aerr := sr.RowsAffected(); aerr == nil {
				res.RowsAffected = &n
			}
		}
	}
	ms := float64(time.Since(start).Microseconds()) / 1000
	entry := queryHistoryEntry{Time: start, SQL: req.SQL, DurationMS: ms, Rows: len(res.Rows), RowsAffected: res.RowsAffected}
	if err != nil {
		entry.Error = err.Error()
	}
	d.queries.add(func(id int64) queryHistoryEntry { entry.ID = id; return entry })
	out := map[string]any{
		"columns": res.Columns, "rows": res.Rows, "rows_affected": res.RowsAffected,
		"truncated": res.Truncated, "duration_ms": ms, "error": nil,
	}
	status := http.StatusOK
	if err != nil {
		out["error"], status = err.Error(), http.StatusBadRequest
	}
	writeDashJSON(w, status, out)
}

// databaseMigrate applies the app's pending migrations.
func (d *dashboard) databaseMigrate(w http.ResponseWriter, r *http.Request) {
	db, _, ok := d.dbDialect(w)
	if !ok {
		return
	}
	src, ok := d.app.migrationSource()
	if !ok {
		dashError(w, http.StatusNotFound, "no migrations directory "+nockMigrationsDir+" or "+legacyMigrationsDir)
		return
	}
	start := time.Now()
	applied, err := src.apply(r.Context(), d.app, db, false)
	out := map[string]any{"applied": orEmpty(applied), "duration_ms": float64(time.Since(start).Microseconds()) / 1000, "error": nil}
	status := http.StatusOK
	if err != nil {
		out["error"], status = err.Error(), http.StatusInternalServerError
		if errors.Is(err, context.Canceled) {
			status = http.StatusRequestTimeout
		}
	}
	writeDashJSON(w, status, out)
}
