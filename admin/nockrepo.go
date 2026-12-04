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

// Version enables optimistic locking on col: an update applies only if the
// row still has the value the form loaded, and sets it to the current time.
// Otherwise it fails with ErrConflict.
func Version(col nock.Col[time.Time]) NockOption {
	return nockOptionFunc(func(c *nockConfig) { c.version = &col })
}

// SoftDelete makes Delete set col to the current time, and List and Find
// skip rows where it is set.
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

func (r *NockRepository[T, ID]) conds(ctx context.Context, live bool) ([]nock.Expr, error) {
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
	if live && r.cfg.softDelete != nil {
		out = append(out, r.cfg.softDelete.IsNull())
	}
	return out, nil
}

func (r *NockRepository[T, ID]) base(ctx context.Context) *nock.SelectQuery {
	if r.cfg.sel != nil {
		return r.cfg.sel(ctx)
	}
	return nock.Select().From(r.table)
}

func (r *NockRepository[T, ID]) List(ctx context.Context, q ListQuery) (Page[T], error) {
	ex, err := r.exec(ctx)
	if err != nil {
		return Page[T]{}, err
	}
	conds, err := r.conds(ctx, true)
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

func (r *NockRepository[T, ID]) Find(ctx context.Context, id ID) (T, error) {
	var zero T
	ex, err := r.exec(ctx)
	if err != nil {
		return zero, err
	}
	conds, err := r.conds(ctx, true)
	if err != nil {
		return zero, err
	}
	row, err := nock.One[T](ctx, ex, r.base(ctx).Where(append(conds, r.pk.Eq(id))...).Limit(1))
	if errors.Is(err, nock.ErrNotFound) {
		return zero, ErrNotFound
	}
	return row, err
}

func (r *NockRepository[T, ID]) versionOf(ctx context.Context, id any) (any, bool, error) {
	if r.cfg.version == nil {
		return nil, false, nil
	}
	ex, err := r.exec(ctx)
	if err != nil {
		return nil, false, err
	}
	conds, err := r.conds(ctx, true)
	if err != nil {
		return nil, false, err
	}
	typed, _ := id.(ID)
	v, err := nock.Scalar[time.Time](ctx, ex, nock.Select(*r.cfg.version).From(r.table).Where(append(conds, r.pk.Eq(typed))...))
	if errors.Is(err, nock.ErrNotFound) {
		return nil, false, ErrNotFound
	}
	return v, err == nil, err
}

func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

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
	conds, err := r.conds(ctx, true)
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

func (r *NockRepository[T, ID]) Delete(ctx context.Context, id ID) error {
	ex, err := r.exec(ctx)
	if err != nil {
		return err
	}
	conds, err := r.conds(ctx, true)
	if err != nil {
		return err
	}
	conds = append(conds, r.pk.Eq(id))
	var q nock.Query = nock.Delete(r.table).Where(conds...)
	if r.cfg.softDelete != nil {
		q = nock.Update(r.table).Set(r.cfg.softDelete.Set(now())).Where(conds...)
	}
	res, err := nock.Exec(ctx, ex, q)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}
