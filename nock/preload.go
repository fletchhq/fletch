package nock

import (
	"context"
	"fmt"
	"reflect"
)

// Relation is a foreign key: FromTable.FromColumn references
// ToTable.ToColumn. Generated code declares one per References(...).
type Relation struct {
	Name       string
	FromTable  string
	FromColumn string
	ToTable    string
	ToColumn   string
}

// Loader loads one relation for a slice of rows of type R. Build one with
// BelongsTo or HasMany, or use the loaders generated for relations inside
// one module.
type Loader[R any] interface {
	load(ctx context.Context, ex Executor, rows []R) error
}

// Preload loads each relation for rows with one query per relation (in
// chunks of 500 keys), never one per row. Nothing in nock loads lazily.
func Preload[R any](ctx context.Context, ex Executor, rows []R, loaders ...Loader[R]) error {
	if len(rows) == 0 {
		return nil
	}
	for _, l := range loaders {
		if err := l.load(ctx, ex, rows); err != nil {
			return err
		}
	}
	return nil
}

const preloadChunk = 500

type belongsTo[R, T any] struct {
	rel Relation
	key func(*R) any
	set func(*R, *T)
}

// BelongsTo loads, for rows of R (the FromTable), the T row (from ToTable)
// each one references. key returns a row's FromColumn value (nil, or a nil
// pointer, for none); set receives the match.
func BelongsTo[R, T any](rel Relation, key func(*R) any, set func(*R, *T)) Loader[R] {
	return belongsTo[R, T]{rel, key, set}
}

func (l belongsTo[R, T]) load(ctx context.Context, ex Executor, rows []R) error {
	found := map[string]*T{}
	err := loadByKeys(ctx, ex, rows, l.key, l.rel.ToTable, l.rel.ToColumn, func(k string, v *T) { found[k] = v })
	if err != nil {
		return fmt.Errorf("nock: preload %s: %w", l.rel.Name, err)
	}
	for i := range rows {
		if k, ok := keyString(l.key(&rows[i])); ok {
			l.set(&rows[i], found[k])
		}
	}
	return nil
}

type hasMany[R, T any] struct {
	rel Relation
	key func(*R) any
	set func(*R, []T)
}

// HasMany loads, for rows of R (the ToTable), the T rows (from FromTable)
// that reference each one. key returns a row's ToColumn value; set receives
// the matches in the order the database returned them.
func HasMany[R, T any](rel Relation, key func(*R) any, set func(*R, []T)) Loader[R] {
	return hasMany[R, T]{rel, key, set}
}

func (l hasMany[R, T]) load(ctx context.Context, ex Executor, rows []R) error {
	found := map[string][]T{}
	err := loadByKeys(ctx, ex, rows, l.key, l.rel.FromTable, l.rel.FromColumn, func(k string, v *T) { found[k] = append(found[k], *v) })
	if err != nil {
		return fmt.Errorf("nock: preload %s: %w", l.rel.Name, err)
	}
	for i := range rows {
		if k, ok := keyString(l.key(&rows[i])); ok {
			l.set(&rows[i], found[k])
		}
	}
	return nil
}

const preloadKeyCol = "__nock_key"

func loadByKeys[R, V any](ctx context.Context, ex Executor, rows []R, key func(*R) any, table, col string, add func(string, *V)) error {
	seen := map[string]bool{}
	var keys []any
	for i := range rows {
		raw := key(&rows[i])
		k, ok := keyString(raw)
		if !ok || seen[k] {
			continue
		}
		seen[k] = true
		keys = append(keys, deref(raw))
	}
	c := NewCol[any](table, col)
	for start := 0; start < len(keys); start += preloadChunk {
		chunk := keys[start:min(start+preloadChunk, len(keys))]
		q := Select(c.As(preloadKeyCol), Raw(QuoteIdent(table)+".*")).From(T(table)).Where(c.In(chunk...))
		s, args, err := q.ToSQL(ex.Dialect())
		if err != nil {
			return err
		}
		err = eachSQL(ctx, ex, s, args, func(rs RowScanner) error {
			ks := &keyedScanner{inner: rs}
			v := new(V)
			if err := scanInto(ks, v); err != nil {
				return err
			}
			if k, ok := keyString(ks.key); ok {
				add(k, v)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// keyedScanner hides the leading key column from the row's scanner and
// keeps its value.
type keyedScanner struct {
	inner RowScanner
	key   any
}

func (k *keyedScanner) Columns() ([]string, error) {
	cols, err := k.inner.Columns()
	if err != nil {
		return nil, err
	}
	return cols[1:], nil
}

func (k *keyedScanner) Scan(dest ...any) error {
	return k.inner.Scan(append([]any{&k.key}, dest...)...)
}

func deref(v any) any {
	rv := reflect.ValueOf(v)
	for rv.IsValid() && rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil
	}
	return rv.Interface()
}

func keyString(v any) (string, bool) {
	v = deref(v)
	switch x := v.(type) {
	case nil:
		return "", false
	case []byte:
		return string(x), true
	case fmt.Stringer:
		return x.String(), true
	}
	return fmt.Sprint(v), true
}
