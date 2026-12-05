package nock

import "time"

// TrashScope picks rows of a soft-deleted table by their deleted_at column.
// Its zero value, ActiveOnly, hides trashed rows.
type TrashScope uint8

// The trash scopes.
const (
	ActiveOnly TrashScope = iota
	WithTrashed
	OnlyTrashed
)

// Where returns the condition for s on col: col IS NULL for ActiveOnly,
// col IS NOT NULL for OnlyTrashed, and an empty condition for WithTrashed.
// An unknown scope is treated as ActiveOnly.
func (s TrashScope) Where(col Column) Expr {
	switch s {
	case WithTrashed:
		return empty{}
	case OnlyTrashed:
		return WhereTrashed(col)
	}
	return WhereNotDeleted(col)
}

// WhereNotDeleted is col IS NULL: the rows that are not soft-deleted.
func WhereNotDeleted(col Column) Expr { return postfix{e: col, op: "IS NULL"} }

// WhereTrashed is col IS NOT NULL: the soft-deleted rows.
func WhereTrashed(col Column) Expr { return postfix{e: col, op: "IS NOT NULL"} }

// ApplyTrashScope adds scope's condition on col to q and returns q.
func ApplyTrashScope(q *SelectQuery, col Column, scope TrashScope) *SelectQuery {
	return q.Where(scope.Where(col))
}

// SoftDelete starts UPDATE t SET col = at ... AND col IS NULL, so a row
// already in the trash keeps its first deletion time. The col IS NULL
// condition does not count as a Where for the unscoped guard: add the
// rows to delete with Where, or call AllowUnscoped.
func SoftDelete(t TableRef, col Column, at time.Time) *UpdateQuery {
	q := Update(t)
	q.set = []Assignment{{col: col, val: param{at}}}
	q.scope = []Expr{WhereNotDeleted(col)}
	return q
}

// Restore starts UPDATE t SET col = NULL ... AND col IS NOT NULL. Like
// SoftDelete, it needs a Where or AllowUnscoped.
func Restore(t TableRef, col Column) *UpdateQuery {
	q := Update(t)
	q.set = []Assignment{{col: col, val: param{nil}}}
	q.scope = []Expr{WhereTrashed(col)}
	return q
}

// ForceDelete starts a hard DELETE from t, whether or not the rows are in
// the trash. It is Delete under a name that says the row is gone for good.
func ForceDelete(t TableRef) *DeleteQuery { return Delete(t) }
