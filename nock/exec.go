package nock

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode"
)

// RowScanner is the part of *sql.Rows that ScanRow needs.
type RowScanner interface {
	Columns() ([]string, error)
	Scan(dest ...any) error
}

// ScanRower is implemented by generated Row structs: it scans the current
// row by column name with no reflection.
type ScanRower interface {
	ScanRow(s RowScanner) error
}

type errorNormalizer interface{ normalizeError(error) error }

func normalize(ex Executor, err error) error {
	if n, ok := ex.(errorNormalizer); ok {
		return n.normalizeError(err)
	}
	return err
}

// Exec runs q and returns its result.
func Exec(ctx context.Context, ex Executor, q Query) (sql.Result, error) {
	s, args, err := q.ToSQL(ex.Dialect())
	if err != nil {
		return nil, err
	}
	return ex.ExecContext(ctx, s, args...)
}

// All runs q and scans every row into a T: through ScanRow when *T has it,
// by column name into a struct's fields otherwise (a `db:"name"` tag, or the
// field name in snake_case), or as the single column of a scalar T.
func All[T any](ctx context.Context, ex Executor, q Query) ([]T, error) {
	var out []T
	err := each(ctx, ex, q, func(s RowScanner) error {
		var v T
		if err := scanInto(s, &v); err != nil {
			return err
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

// One runs q and scans its first row like All. It returns ErrNotFound when
// there is none.
func One[T any](ctx context.Context, ex Executor, q Query) (T, error) {
	var v T
	found := false
	err := each(ctx, ex, q, func(s RowScanner) error {
		if found {
			return nil
		}
		found = true
		return scanInto(s, &v)
	})
	if err == nil && !found {
		err = ErrNotFound
	}
	return v, err
}

// Scalar runs q and returns the single column of its first row, such as a
// COUNT(*). It returns ErrNotFound when there is no row.
func Scalar[T any](ctx context.Context, ex Executor, q Query) (T, error) {
	var v T
	found := false
	err := each(ctx, ex, q, func(s RowScanner) error {
		if found {
			return nil
		}
		found = true
		return s.Scan(scanDest(&v))
	})
	if err == nil && !found {
		err = ErrNotFound
	}
	return v, err
}

func each(ctx context.Context, ex Executor, q Query, fn func(RowScanner) error) error {
	s, args, err := q.ToSQL(ex.Dialect())
	if err != nil {
		return err
	}
	return eachSQL(ctx, ex, s, args, fn)
}

func eachSQL(ctx context.Context, ex Executor, s string, args []any, fn func(RowScanner) error) error {
	if rq, ok := ex.(RowsQuerier); ok {
		return rq.QueryRows(ctx, s, args, fn)
	}
	rows, err := ex.QueryContext(ctx, s, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	rs := &cachedScanner{rows: rows, cols: cols}
	for rows.Next() {
		if err := fn(rs); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return normalize(ex, err)
	}
	return normalize(ex, rows.Close())
}

type cachedScanner struct {
	rows *sql.Rows
	cols []string
}

func (c *cachedScanner) Columns() ([]string, error) { return c.cols, nil }
func (c *cachedScanner) Scan(dest ...any) error     { return c.rows.Scan(dest...) }

var (
	scannerType = reflect.TypeFor[sql.Scanner]()
	timeType    = reflect.TypeFor[time.Time]()
)

func scanInto(s RowScanner, dst any) error {
	if r, ok := dst.(ScanRower); ok {
		return r.ScanRow(s)
	}
	v := reflect.ValueOf(dst).Elem()
	t := v.Type()
	if t.Kind() != reflect.Struct || t == timeType || reflect.PointerTo(t).Implements(scannerType) {
		return s.Scan(scanDest(dst))
	}
	cols, err := s.Columns()
	if err != nil {
		return err
	}
	fields := structFields(t)
	dest := make([]any, len(cols))
	for i, c := range cols {
		idx, ok := fields[c]
		if !ok {
			return fmt.Errorf("nock: column %q has no field in %s", c, t)
		}
		dest[i] = scanDest(v.FieldByIndex(idx).Addr().Interface())
	}
	return s.Scan(dest...)
}

var fieldCache sync.Map

func structFields(t reflect.Type) map[string][]int {
	if m, ok := fieldCache.Load(t); ok {
		return m.(map[string][]int)
	}
	m := map[string][]int{}
	var walk func(t reflect.Type, prefix []int)
	walk = func(t reflect.Type, prefix []int) {
		for i := range t.NumField() {
			f := t.Field(i)
			idx := append(append([]int(nil), prefix...), i)
			tag := f.Tag.Get("db")
			if tag == "-" || !f.IsExported() {
				continue
			}
			if f.Anonymous && tag == "" && f.Type.Kind() == reflect.Struct && f.Type != timeType {
				walk(f.Type, idx)
				continue
			}
			name := tag
			if name == "" {
				name = SnakeCase(f.Name)
			}
			if _, dup := m[name]; !dup {
				m[name] = idx
			}
		}
	}
	walk(t, nil)
	fieldCache.Store(t, m)
	return m
}

// SnakeCase turns a Go name into a column name: AgentID is agent_id,
// HTTPStatus is http_status.
func SnakeCase(s string) string {
	rs := []rune(s)
	var b strings.Builder
	for i, r := range rs {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1]) ||
				(i+1 < len(rs) && unicode.IsLower(rs[i+1]) && unicode.IsUpper(rs[i-1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Tx runs fn in a transaction that commits when fn returns nil and rolls
// back when it returns an error or panics.
func Tx(ctx context.Context, db DB, fn func(tx Executor) error) error {
	return runTx(ctx, db, nil, fn)
}

// ReadOnlyTx runs fn in a transaction that cannot write: READ ONLY on
// Postgres, PRAGMA query_only on SQLite.
func ReadOnlyTx(ctx context.Context, db DB, fn func(tx Executor) error) error {
	return runTx(ctx, db, &sql.TxOptions{ReadOnly: true}, fn)
}

func runTx(ctx context.Context, db DB, opts *sql.TxOptions, fn func(Executor) error) (err error) {
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(tx); err != nil {
		return errors.Join(err, ignoreDone(tx.Rollback()))
	}
	return tx.Commit()
}

func ignoreDone(err error) error {
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return err
}
