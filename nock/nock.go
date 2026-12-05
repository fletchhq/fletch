// Package nock is Fletch's standalone, pure-Go database toolkit: a
// compile-time-typed SQL builder, plain-struct scanning, transactions, and
// explicit relation preloading over database/sql. It is not an ORM: rows are
// plain structs, queries are values you can print with ToSQL, and nothing
// loads lazily. The core package uses only the standard library; drivers
// live in nock/sqlite and nock/postgres.
package nock

import "errors"

// Dialect is the SQL flavor a query is rendered for.
type Dialect string

// The SQL dialects a query can be rendered for.
const (
	Postgres Dialect = "postgres"
	SQLite   Dialect = "sqlite"
)

type notFoundError struct{}

func (notFoundError) Error() string { return "nock: not found" }

// NotFound lets packages that cannot import nock, such as router, recognize
// the error by interface{ NotFound() bool } and answer 404.
func (notFoundError) NotFound() bool { return true }

var (
	// ErrNotFound is returned by One and Scalar when the query yields no row.
	// It has a NotFound() bool method.
	ErrNotFound error = notFoundError{}
	// ErrUniqueViolation wraps a driver's unique or primary key violation.
	ErrUniqueViolation = errors.New("nock: unique violation")
	// ErrForeignKey wraps a driver's foreign key violation.
	ErrForeignKey = errors.New("nock: foreign key violation")
	// ErrUnscopedMutation is returned by ToSQL for an Update or Delete with
	// no Where condition, unless AllowUnscoped was called.
	ErrUnscopedMutation = errors.New("nock: update or delete without a where condition (call AllowUnscoped to mean it)")
)

// Optional is a value that may be unset, set to NULL, or set to a value. Its
// zero value is unset. Generated New and Patch structs use it for columns
// that may be left out of an insert or update.
type Optional[T any] struct {
	v     T
	state uint8
}

const (
	optUnset uint8 = iota
	optNull
	optValue
)

// Some returns an Optional set to v.
func Some[T any](v T) Optional[T] { return Optional[T]{v: v, state: optValue} }

// Null returns an Optional set to SQL NULL.
func Null[T any]() Optional[T] { return Optional[T]{state: optNull} }

// IsSet reports whether o was set, to a value or to NULL.
func (o Optional[T]) IsSet() bool { return o.state != optUnset }

// IsNull reports whether o was set to NULL.
func (o Optional[T]) IsNull() bool { return o.state == optNull }

// Value returns the value o holds, or the zero value when o is unset or NULL.
func (o Optional[T]) Value() T { return o.v }

func (o Optional[T]) arg() any {
	if o.state == optNull {
		return nil
	}
	return o.v
}
