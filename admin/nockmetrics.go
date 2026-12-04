package admin

import (
	"context"
	"errors"
	"time"

	"github.com/fletchhq/fletch/nock"
)

// metricCTE names the query a metric helper measures. The helpers wrap the
// caller's query as a common table expression and never change it, so one
// query can back several widgets computed at once.
const metricCTE = "admin_metric"

var errNoMetricDB = errors.New("admin: metric helpers need a panel with WithDB, or a nock transaction")

func metricExec(ctx context.Context) (nock.Executor, error) {
	if ex := Exec(ctx); ex != nil {
		return ex, nil
	}
	return nil, errNoMetricDB
}

func inRange(at nock.Col[time.Time], r Range) nock.Expr {
	c := nock.NewCol[time.Time](metricCTE, at.ColumnName())
	return nock.And(c.Gte(r.From.UTC()), c.Lt(r.To.UTC()))
}

// CountOf counts the rows of q whose at falls in the range, and in the
// range before it. q must select at's column, as nock.Select() (every
// column) does:
//
//	admin.CountOf(nock.Select().From(Orders).Where(Orders.Status.Neq("void")), Orders.PlacedAt)
func CountOf(q *nock.SelectQuery, at nock.Col[time.Time]) func(ctx context.Context, r Range) (ValueResult, error) {
	return func(ctx context.Context, r Range) (ValueResult, error) {
		ex, err := metricExec(ctx)
		if err != nil {
			return ValueResult{}, err
		}
		count := func(r Range) (int64, error) {
			return nock.Scalar[int64](ctx, ex, nock.With(metricCTE, q).Select(nock.CountAll()).From(nock.T(metricCTE)).Where(inRange(at, r)))
		}
		var v ValueResult
		if v.Current, err = count(r); err != nil {
			return v, err
		}
		v.Previous, err = count(r.Previous())
		return v, err
	}
}

// SumOf sums value over the rows of q whose at falls in the range, and in
// the range before it. q must select both columns.
func SumOf(q *nock.SelectQuery, value nock.Col[int64], at nock.Col[time.Time]) func(ctx context.Context, r Range) (ValueResult, error) {
	return func(ctx context.Context, r Range) (ValueResult, error) {
		ex, err := metricExec(ctx)
		if err != nil {
			return ValueResult{}, err
		}
		v := nock.NewCol[int64](metricCTE, value.ColumnName())
		sum := func(r Range) (int64, error) {
			return nock.Scalar[int64](ctx, ex, nock.With(metricCTE, q).Select(nock.Coalesce(nock.Sum(v), 0)).From(nock.T(metricCTE)).Where(inRange(at, r)))
		}
		var out ValueResult
		if out.Current, err = sum(r); err != nil {
			return out, err
		}
		out.Previous, err = sum(r.Previous())
		return out, err
	}
}

type trendRow struct {
	At    time.Time `db:"at"`
	Value int64     `db:"value"`
}

// TrendOf is one point per bucket of the range: the sum of value over the
// rows of q whose at falls in it, or their count when value is the zero
// Col. Postgres groups in SQL with date_trunc in the panel's time zone;
// SQLite, whose dates are text, groups the range's rows in Go.
func TrendOf(q *nock.SelectQuery, at nock.Col[time.Time], value nock.Col[int64], b Bucket) func(ctx context.Context, r Range) ([]Point, error) {
	return func(ctx context.Context, r Range) ([]Point, error) {
		ex, err := metricExec(ctx)
		if err != nil {
			return nil, err
		}
		atc := nock.NewCol[time.Time](metricCTE, at.ColumnName())
		var val nock.Expr = nock.Raw("1")
		if value.ColumnName() != "" {
			val = nock.NewCol[int64](metricCTE, value.ColumnName())
		}
		loc := r.From.Location()
		var rows []trendRow
		if ex.Dialect() == nock.Postgres {
			unit := map[Bucket]string{Day: "day", Week: "week", Month: "month"}[b]
			bucket := nock.Raw("date_trunc('"+unit+"', ? AT TIME ZONE ?)", atc, loc.String())
			rows, err = nock.All[trendRow](ctx, ex, nock.With(metricCTE, q).
				Select(nock.As(bucket, "at"), nock.As(nock.Coalesce(nock.Sum(val), 0), "value")).
				From(nock.T(metricCTE)).Where(inRange(at, r)).GroupBy(nock.Raw("1")))
			for i := range rows {
				t := rows[i].At
				rows[i].At = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
			}
		} else {
			rows, err = nock.All[trendRow](ctx, ex, nock.With(metricCTE, q).
				Select(nock.As(atc, "at"), nock.As(val, "value")).
				From(nock.T(metricCTE)).Where(inRange(at, r)))
		}
		if err != nil {
			return nil, err
		}
		pts := make([]Point, len(rows))
		for i, row := range rows {
			pts[i] = Point{At: row.At.In(loc), Value: row.Value}
		}
		return b.fill(r, pts, loc), nil
	}
}
