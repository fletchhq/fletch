package admin

import (
	"context"
	"errors"
	"time"

	"github.com/fletchhq/fletch/nock"
)

// NockOption configures a NockRepository.
type NockOption interface{ applyNock(*nockConfig) }

type nockOptionFunc func(*nockConfig)

func (f nockOptionFunc) applyNock(c *nockConfig) { f(c) }

type nockConfig struct {
	sel        func(ctx context.Context) *nock.SelectQuery
	scope      func(ctx context.Context) (nock.Expr, error)
	unscoped   bool
	version    *nock.Col[time.Time]
	softDelete *nock.Col[time.Time]
	before     func(ctx context.Context, tx any, id any, ch *Changes) error
	after      func(ctx context.Context, tx any, id any, ch Changes) error
}

// BaseQuery sets the base query, for joins or computed columns. It must
// select the primary key. Default: SELECT * FROM table.
func BaseQuery(fn func(ctx context.Context) *nock.SelectQuery) NockOption {
	return nockOptionFunc(func(c *nockConfig) { c.sel = fn })
}

// Scope adds a condition to every List, Find, Update, and Delete, such as a
// tenant filter. An error denies the call.
func Scope(fn func(ctx context.Context) (nock.Expr, error)) NockOption {
	return nockOptionFunc(func(c *nockConfig) { c.scope = fn })
}

// Unscoped marks a repository that deliberately lists every row, such as
// one on an internal panel. It changes nothing at run time; it tells
// fletch check (W0708) that the missing Scope is intended.
func Unscoped() NockOption {
	return nockOptionFunc(func(c *nockConfig) { c.unscoped = true })
}

// Version enables optimistic locking on col: an update applies only if the
// row still has the value the form loaded, and sets it to the current time.
// Otherwise it fails with ErrConflict.
func Version(col nock.Col[time.Time]) NockOption {
	return nockOptionFunc(func(c *nockConfig) { c.version = &col })
}

// SoftDelete makes Delete set col to the current time, and List and Find
// skip rows where it is set. List shows them when its ListQuery asks with
// Trash, and the repository is SoftDeletable: FindTrashed, Restore, and
// ForceDelete reach trashed rows. Pair it with the resource's
// WithSoftDeletes for the Trashed filter and the Restore and Force delete
// actions.
func SoftDelete(col nock.Col[time.Time]) NockOption {
	return nockOptionFunc(func(c *nockConfig) { c.softDelete = &col })
}

// BeforeWrite runs inside the write's transaction before Create (id nil)
// and Update, and may add assignments to ch.
func BeforeWrite[ID comparable](fn func(ctx context.Context, tx any, id *ID, ch *Changes) error) NockOption {
	return nockOptionFunc(func(c *nockConfig) {
		c.before = func(ctx context.Context, tx any, id any, ch *Changes) error {
			p, _ := id.(*ID)
			return fn(ctx, tx, p, ch)
		}
	})
}

// AfterWrite runs inside the write's transaction after Create and Update,
// for side effects that must commit with it, such as quiver.EnqueueTx.
func AfterWrite[ID comparable](fn func(ctx context.Context, tx any, id ID, ch Changes) error) NockOption {
	return nockOptionFunc(func(c *nockConfig) {
		c.after = func(ctx context.Context, tx any, id any, ch Changes) error {
			v, _ := id.(ID)
			return fn(ctx, tx, v, ch)
		}
	})
}

// NockRepository is a Repository and Writer over one Nock table. Rows scan
// through nock.All, so a generated ScanRow keeps the path reflection-free.
type NockRepository[T any, ID comparable] struct {
	table nock.TableRef
	pk    nock.Col[ID]
	cfg   nockConfig
}

// NockRepo returns a repository over table with primary key pk.
func NockRepo[T any, ID comparable](table nock.TableRef, pk nock.Col[ID], opts ...NockOption) *NockRepository[T, ID] {
	r := &NockRepository[T, ID]{table: table, pk: pk}
	for _, o := range opts {
		o.applyNock(&r.cfg)
	}
	return r
}

var errNoExecutor = errors.New("admin: NockRepo needs a panel WithDB or a nock transaction")

func (r *NockRepository[T, ID]) exec(ctx context.Context) (nock.Executor, error) {
	if ex := Exec(ctx); ex != nil {
		return ex, nil
	}
	return nil, errNoExecutor
}

// conds is the repository's Scope plus, with SoftDelete, the trash
// condition of trash.
func (r *NockRepository[T, ID]) conds(ctx context.Context, trash nock.TrashScope) ([]nock.Expr, error) {
	var out []nock.Expr
	if r.cfg.scope != nil {
		e, err := r.cfg.scope(ctx)
		if err != nil {
			return nil, err
		}
		if e != nil {
			out = append(out, e)
		}
	}
	if r.cfg.softDelete != nil {
		out = append(out, trash.Where(*r.cfg.softDelete))
	}
	return out, nil
}

func (r *NockRepository[T, ID]) base(ctx context.Context) *nock.SelectQuery {
	if r.cfg.sel != nil {
		return r.cfg.sel(ctx)
	}
	return nock.Select().From(r.table)
}

// List returns the page of rows that q selects.
func (r *NockRepository[T, ID]) List(ctx context.Context, q ListQuery) (Page[T], error) {
	ex, err := r.exec(ctx)
	if err != nil {
		return Page[T]{}, err
	}
	conds, err := r.conds(ctx, q.Trash)
	if err != nil {
		return Page[T]{}, err
	}
	sel := r.base(ctx).Where(append(conds, q.Where...)...)
	var orders []nock.Order
	for _, s := range q.Sort {
		e, ok := q.sortExprs[s.Key]
		if !ok {
			continue
		}
		if s.Desc {
			orders = append(orders, nock.Desc(e))
		} else {
			orders = append(orders, nock.Asc(e))
		}
	}
	sel = sel.OrderBy(append(orders, nock.Asc(r.pk))...)
	res, err := nock.Paginate[T](ctx, ex, sel, q.Page, q.PerPage)
	if err != nil {
		return Page[T]{}, err
	}
	return Page[T]{Items: res.Items, PageMeta: res.PageMeta}, nil
}

// Find returns the row with id, or ErrNotFound when it is missing or out of
// scope.
func (r *NockRepository[T, ID]) Find(ctx context.Context, id ID) (T, error) {
	var zero T
	ex, err := r.exec(ctx)
	if err != nil {
		return zero, err
	}
	conds, err := r.conds(ctx, nock.ActiveOnly)
	if err != nil {
		return zero, err
	}
	row, err := nock.One[T](ctx, ex, r.base(ctx).Where(append(conds, r.pk.Eq(id))...).Limit(1))
	if errors.Is(err, nock.ErrNotFound) {
		return zero, ErrNotFound
	}
	return row, err
}

const (
	versionCTE   = "fletch_admin_row"
	versionAlias = "fletch_admin_version"
)

// findVersioned reads the row and its Version column in one statement:
// WITH row AS (<base query>) SELECT row.*, table.<version> FROM row JOIN
// table ON table.pk = <id>, so a BaseQuery need not project the version or
// keep the pk under its own name. Two queries could pair an old row with the
// version of a newer commit, and a save would then overwrite that commit
// without a conflict.
func (r *NockRepository[T, ID]) findVersioned(ctx context.Context, id any) (any, any, error) {
	typed, _ := id.(ID)
	if r.cfg.version == nil {
		row, err := r.Find(ctx, typed)
		if err != nil {
			return nil, nil, err
		}
		return row, nil, nil
	}
	ex, err := r.exec(ctx)
	if err != nil {
		return nil, nil, err
	}
	conds, err := r.conds(ctx, nock.ActiveOnly)
	if err != nil {
		return nil, nil, err
	}
	q := nock.With(versionCTE, r.base(ctx).Where(append(conds, r.pk.Eq(typed))...).Limit(1)).
		Select(nock.Raw(nock.QuoteIdent(versionCTE)+".*"), nock.As(*r.cfg.version, versionAlias)).
		From(nock.T(versionCTE)).
		Join(r.table, r.pk.Eq(typed))
	tap := &versionTap{Executor: ex}
	row, err := nock.One[T](ctx, tap, q)
	if errors.Is(err, nock.ErrNotFound) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	return row, tap.v, nil
}

// versionTap runs a query whose last column is the version: the row scan
// sees the other columns, and the tap keeps the version.
type versionTap struct {
	nock.Executor
	v time.Time
}

func (t *versionTap) QueryRows(ctx context.Context, query string, args []any, fn func(nock.RowScanner) error) error {
	wrap := func(s nock.RowScanner) error { return fn(tapScanner{s, t}) }
	if rq, ok := t.Executor.(nock.RowsQuerier); ok {
		return rq.QueryRows(ctx, query, args, wrap)
	}
	rows, err := t.Executor.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := wrap(rows); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return rows.Close()
}

type tapScanner struct {
	s nock.RowScanner
	t *versionTap
}

func (s tapScanner) Columns() ([]string, error) {
	cols, err := s.s.Columns()
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 || cols[len(cols)-1] != versionAlias {
		return nil, errors.New("admin: versioned read lost its version column")
	}
	return cols[:len(cols)-1], nil
}

func (s tapScanner) Scan(dest ...any) error {
	var v nock.Time
	if err := s.s.Scan(append(dest, &v)...); err != nil {
		return err
	}
	s.t.v = v.Time
	return nil
}

func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// Create inserts a row from ch and returns its ID.
func (r *NockRepository[T, ID]) Create(ctx context.Context, ch Changes) (ID, error) {
	var zero ID
	ex, err := r.exec(ctx)
	if err != nil {
		return zero, err
	}
	tx := CurrentTx(ctx)
	if r.cfg.before != nil {
		if err := r.cfg.before(ctx, tx, (*ID)(nil), &ch); err != nil {
			return zero, err
		}
	}
	as := ch.Assignments()
	if r.cfg.version != nil {
		as = append(as, r.cfg.version.Set(now()))
	}
	id, err := nock.Scalar[ID](ctx, ex, nock.Insert(r.table).Values(as...).Returning(r.pk))
	if err != nil {
		return zero, err
	}
	if r.cfg.after != nil {
		if err := r.cfg.after(ctx, tx, id, ch); err != nil {
			return zero, err
		}
	}
	return id, nil
}

// Update applies ch to the row with id.
func (r *NockRepository[T, ID]) Update(ctx context.Context, id ID, ch Changes) error {
	ex, err := r.exec(ctx)
	if err != nil {
		return err
	}
	tx := CurrentTx(ctx)
	if r.cfg.before != nil {
		if err := r.cfg.before(ctx, tx, &id, &ch); err != nil {
			return err
		}
	}
	conds, err := r.conds(ctx, nock.ActiveOnly)
	if err != nil {
		return err
	}
	as := ch.Assignments()
	conds = append(conds, r.pk.Eq(id))
	versioned := r.cfg.version != nil && ch.version != nil
	if versioned {
		want, _ := ch.version.(time.Time)
		conds = append(conds, r.cfg.version.Eq(want))
		as = append(as, r.cfg.version.Set(now()))
	}
	if len(as) == 0 {
		return nil
	}
	res, err := nock.Exec(ctx, ex, nock.Update(r.table).Set(as...).Where(conds...))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		if versioned {
			if _, ferr := r.Find(ctx, id); ferr == nil {
				return ErrConflict
			}
		}
		return ErrNotFound
	}
	if r.cfg.after != nil {
		return r.cfg.after(ctx, tx, id, ch)
	}
	return nil
}

// Delete deletes the row with id.
func (r *NockRepository[T, ID]) Delete(ctx context.Context, id ID) error {
	ex, err := r.exec(ctx)
	if err != nil {
		return err
	}
	conds, err := r.conds(ctx, nock.WithTrashed)
	if err != nil {
		return err
	}
	conds = append(conds, r.pk.Eq(id))
	var q nock.Query = nock.Delete(r.table).Where(conds...)
	if r.cfg.softDelete != nil {
		q = nock.SoftDelete(r.table, *r.cfg.softDelete, now()).Where(conds...)
	}
	return r.execOne(ctx, ex, q)
}

func (r *NockRepository[T, ID]) execOne(ctx context.Context, ex nock.Executor, q nock.Query) error {
	res, err := nock.Exec(ctx, ex, q)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

var errNoSoftDelete = errors.New("admin: NockRepo has no SoftDelete column")

func (r *NockRepository[T, ID]) softDeletes() bool { return r.cfg.softDelete != nil }

// trashExec is the executor and the Scope conditions of a trash operation.
func (r *NockRepository[T, ID]) trashExec(ctx context.Context, trash nock.TrashScope) (nock.Executor, []nock.Expr, error) {
	if r.cfg.softDelete == nil {
		return nil, nil, errNoSoftDelete
	}
	ex, err := r.exec(ctx)
	if err != nil {
		return nil, nil, err
	}
	conds, err := r.conds(ctx, trash)
	return ex, conds, err
}

// FindTrashed returns the trashed row with id, or ErrNotFound when it is
// missing, live, or out of scope.
func (r *NockRepository[T, ID]) FindTrashed(ctx context.Context, id ID) (T, error) {
	var zero T
	ex, conds, err := r.trashExec(ctx, nock.OnlyTrashed)
	if err != nil {
		return zero, err
	}
	row, err := nock.One[T](ctx, ex, r.base(ctx).Where(append(conds, r.pk.Eq(id))...).Limit(1))
	if errors.Is(err, nock.ErrNotFound) {
		return zero, ErrNotFound
	}
	return row, err
}

// Trashed reports which of ids are trashed rows in scope.
func (r *NockRepository[T, ID]) Trashed(ctx context.Context, ids []ID) (map[ID]bool, error) {
	out := map[ID]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	ex, conds, err := r.trashExec(ctx, nock.OnlyTrashed)
	if err != nil {
		return nil, err
	}
	got, err := nock.All[ID](ctx, ex, nock.Select(r.pk).From(r.table).Where(append(conds, r.pk.In(ids...))...))
	if err != nil {
		return nil, err
	}
	for _, id := range got {
		out[id] = true
	}
	return out, nil
}

// Restore clears the SoftDelete column of the trashed row with id.
func (r *NockRepository[T, ID]) Restore(ctx context.Context, id ID) error {
	ex, conds, err := r.trashExec(ctx, nock.WithTrashed)
	if err != nil {
		return err
	}
	return r.execOne(ctx, ex, nock.Restore(r.table, *r.cfg.softDelete).Where(append(conds, r.pk.Eq(id))...))
}

// ForceDelete deletes the row with id for good, trashed or not.
func (r *NockRepository[T, ID]) ForceDelete(ctx context.Context, id ID) error {
	ex, conds, err := r.trashExec(ctx, nock.WithTrashed)
	if err != nil {
		return err
	}
	return r.execOne(ctx, ex, nock.ForceDelete(r.table).Where(append(conds, r.pk.Eq(id))...))
}
