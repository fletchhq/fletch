package admin

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/fletchhq/fletch/nock"
)

// Repository is what a resource reads through. Writes, streaming, and option
// lookup are optional: a repository that does not implement Writer makes its
// resource read-only.
type Repository[T any, ID comparable] interface {
	List(ctx context.Context, q ListQuery) (Page[T], error)
	// Find returns ErrNotFound when the row is missing or out of scope.
	Find(ctx context.Context, id ID) (T, error)
}

// Writer is implemented by repositories whose rows the panel may create,
// update, and delete.
type Writer[T any, ID comparable] interface {
	Create(ctx context.Context, ch Changes) (ID, error)
	Update(ctx context.Context, id ID, ch Changes) error
	Delete(ctx context.Context, id ID) error
}

// SoftDeletable is implemented by repositories whose Delete moves a row to
// the trash instead of removing it. List, Find, and every other read keep
// trashed rows out unless the ListQuery asks for them with Trash. A
// resource with WithSoftDeletes uses it for its Trashed filter and its
// Restore and Force delete actions.
type SoftDeletable[T any, ID comparable] interface {
	// FindTrashed returns the trashed row with id, or ErrNotFound when it is
	// missing, not trashed, or out of scope.
	FindTrashed(ctx context.Context, id ID) (T, error)
	// Trashed reports which of ids are trashed rows in scope.
	Trashed(ctx context.Context, ids []ID) (map[ID]bool, error)
	// Restore takes the trashed row with id out of the trash, or returns
	// ErrNotFound.
	Restore(ctx context.Context, id ID) error
	// ForceDelete removes the row with id for good, trashed or not, or
	// returns ErrNotFound.
	ForceDelete(ctx context.Context, id ID) error
}

// Streamer is implemented by repositories that can stream every row of a
// query, for exports.
type Streamer[T any] interface {
	Each(ctx context.Context, q ListQuery, fn func(*T) error) error
}

// Optioner is implemented by repositories that answer picker and search
// lookups more cheaply than List.
type Optioner interface {
	Options(ctx context.Context, term string, limit int) ([]OptionItem, error)
}

// OptionItem is one row of an Optioner answer.
type OptionItem struct {
	ID       string
	Title    string
	Subtitle string
}

// ListQuery is an index request after the panel allow-listed and clamped it.
type ListQuery struct {
	Search string
	// Sort keys are always names of Sortable fields.
	Sort    []SortKey
	Filters []FilterValue
	// Where holds conditions the panel compiled from column-bound fields,
	// such as the search over Searchable columns. NockRepo applies them.
	Where []nock.Expr
	// Trash picks live rows (the zero value), trashed rows too, or only
	// trashed rows, from the Trashed filter of a resource with
	// WithSoftDeletes. A SoftDeletable repository applies it in List.
	Trash         nock.TrashScope
	Lens          string
	Parent        *ParentRef
	Page, PerPage int

	sortExprs map[string]nock.Expr
}

// Offset is the number of rows before the requested page.
func (q ListQuery) Offset() int {
	page, per := nock.ClampPage(q.Page, q.PerPage)
	return (page - 1) * per
}

// SortKey is one key of a multi-column sort.
type SortKey struct {
	Key  string
	Desc bool
}

// FilterValue is one active filter of a ListQuery.
type FilterValue struct {
	Key, Op string
	Values  []string
}

// ParentRef names the parent row of a relation manager.
type ParentRef struct {
	Relation string
	ID       any
}

// Page is one page of rows.
type Page[T any] struct {
	Items []T
	nock.PageMeta
}

// NewPage builds the page q asked for from its rows and the total row count.
func NewPage[T any](items []T, q ListQuery, total int64) Page[T] {
	return Page[T]{Items: items, PageMeta: nock.NewPageMeta(q.Page, q.PerPage, total)}
}

var (
	// ErrNotFound means the row is missing or outside the caller's scope.
	// errors.Is also matches nock.ErrNotFound against it.
	ErrNotFound error = notFoundError{}
	// ErrConflict means the row changed after the form loaded it.
	ErrConflict = errors.New("admin: the record was changed by someone else")
)

type notFoundError struct{}

func (notFoundError) Error() string        { return "admin: not found" }
func (notFoundError) NotFound() bool       { return true }
func (notFoundError) Is(target error) bool { return target == nock.ErrNotFound }
func isNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, nock.ErrNotFound)
}

// FieldErrors maps field names to messages. Validation and repository
// errors of this type are shown beside their fields.
type FieldErrors struct {
	msgs map[string]string
}

// FieldError returns an error that marks one field invalid.
func FieldError(name, msg string) error {
	e := &FieldErrors{}
	e.Add(name, msg)
	return e
}

// Add records msg for name, keeping the first message per field.
func (e *FieldErrors) Add(name, msg string) {
	if e.msgs == nil {
		e.msgs = map[string]string{}
	}
	if _, dup := e.msgs[name]; !dup {
		e.msgs[name] = msg
	}
}

// Get returns the message for name, or "".
func (e *FieldErrors) Get(name string) string { return e.msgs[name] }

// Len is the number of invalid fields.
func (e *FieldErrors) Len() int { return len(e.msgs) }

// Fields returns a copy of the messages by field name.
func (e *FieldErrors) Fields() map[string]string {
	out := make(map[string]string, len(e.msgs))
	for k, v := range e.msgs {
		out[k] = v
	}
	return out
}

func (e *FieldErrors) Error() string {
	names := make([]string, 0, len(e.msgs))
	for n := range e.msgs {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = n + ": " + e.msgs[n]
	}
	return "admin: invalid fields: " + strings.Join(parts, "; ")
}

// Changes is the validated set of fields a form changed and the caller may
// edit. Fields the user left alone are absent, so an update never rewrites
// a column nobody touched.
type Changes struct {
	names   []string
	vals    map[string]changeValue
	extra   []nock.Assignment
	version any
}

type changeValue struct {
	v      any
	null   bool
	assign func(v any, null bool) (nock.Assignment, bool)
}

func (c *Changes) set(name string, cv changeValue) {
	if c.vals == nil {
		c.vals = map[string]changeValue{}
	}
	if _, ok := c.vals[name]; !ok {
		c.names = append(c.names, name)
	}
	c.vals[name] = cv
}

// Names lists the changed fields in form order.
func (c Changes) Names() []string { return slices.Clone(c.names) }

// Has reports whether name changed.
func (c Changes) Has(name string) bool {
	_, ok := c.vals[name]
	return ok
}

// Len is the number of changed fields.
func (c Changes) Len() int { return len(c.names) }

// Assignments returns a nock assignment for each changed field bound with
// Col or ColJSON, then those added with Assign.
func (c Changes) Assignments() []nock.Assignment {
	var out []nock.Assignment
	for _, n := range c.names {
		cv := c.vals[n]
		if cv.assign == nil {
			continue
		}
		if a, ok := cv.assign(cv.v, cv.null); ok {
			out = append(out, a)
		}
	}
	return append(out, c.extra...)
}

// Assign adds assignments that are not form fields, such as a tenant column
// set in a BeforeWrite hook.
func (c *Changes) Assign(as ...nock.Assignment) { c.extra = append(c.extra, as...) }

// Change returns the new value of field name. set is false when the field
// did not change; null is true when it changed to NULL.
func Change[V any](c Changes, name string) (v V, set bool, null bool) {
	cv, ok := c.vals[name]
	if !ok {
		return v, false, false
	}
	if cv.null {
		return v, true, true
	}
	v, _ = cv.v.(V)
	return v, true, false
}
