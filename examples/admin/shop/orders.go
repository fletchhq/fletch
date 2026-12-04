package shop

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
)

var (
	Orders        = nock.T("orders")
	OrderID       = nock.NewCol[string]("orders", "id")
	OrderNumber   = nock.NewCol[string]("orders", "number")
	OrderStatus   = nock.NewCol[string]("orders", "status")
	OrderBuyer    = nock.NewCol[string]("orders", "buyer")
	OrderPartner  = nock.NewCol[string]("orders", "partner")
	OrderProduct  = nock.NewCol[int64]("orders", "product_id")
	OrderTotal    = nock.NewCol[int64]("orders", "total_cents")
	OrderMargin   = nock.NewCol[int64]("orders", "margin_cents")
	OrderRefunded = nock.NewCol[int64]("orders", "refunded_cents")
	OrderPlacedAt = nock.NewCol[time.Time]("orders", "placed_at")
)

// Order is an order joined with its product name.
type Order struct {
	ID, Number, Status, Buyer, Partner string
	Product                            string
	TotalCents, MarginCents            int64
	RefundedCents                      int64
	PlacedAt                           time.Time
}

// OrderRepo is a read-only admin.Repository written in plain SQL, the way
// an app with sqlc queries would write one. It is scoped to the partner
// attribute of the subject.
type OrderRepo struct {
	DB      *sql.DB
	Dialect nock.Dialect
}

var orderSorts = map[string]string{"number": "o.number", "total": "o.total_cents", "placed_at": "o.placed_at"}

const orderCols = `o.id, o.number, o.status, o.buyer, o.partner, p.name, o.total_cents, o.margin_cents, o.refunded_cents, o.placed_at`

type sqlArgs struct {
	d    nock.Dialect
	args []any
}

func (a *sqlArgs) add(v any) string {
	a.args = append(a.args, v)
	if a.d == nock.Postgres {
		return fmt.Sprintf("$%d", len(a.args))
	}
	return "?"
}

func (r OrderRepo) where(ctx context.Context, a *sqlArgs, search string, filters ...admin.FilterValue) string {
	var conds []string
	if s, _ := rbac.SubjectFrom(ctx); s.Attrs["partner"] != nil {
		conds = append(conds, "o.partner = "+a.add(fmt.Sprint(s.Attrs["partner"])))
	}
	for _, f := range filters {
		switch f.Key {
		case "status":
			ph := make([]string, len(f.Values))
			for i, v := range f.Values {
				ph[i] = a.add(v)
			}
			conds = append(conds, "o.status IN ("+strings.Join(ph, ", ")+")")
		case "placed":
			from, to := admin.DateRange(ctx, f)
			if !from.IsZero() {
				conds = append(conds, "o.placed_at >= "+a.add(from.UTC()))
			}
			if !to.IsZero() {
				conds = append(conds, "o.placed_at < "+a.add(to.UTC()))
			}
		}
	}
	if search != "" {
		like := "%" + strings.ToLower(nock.EscapeLike(search)) + "%"
		conds = append(conds, fmt.Sprintf(`(lower(o.number) LIKE %s ESCAPE '\' OR lower(o.buyer) LIKE %s ESCAPE '\')`, a.add(like), a.add(like)))
	}
	if len(conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(conds, " AND ")
}

func scanOrder(s interface{ Scan(...any) error }) (Order, error) {
	var o Order
	err := s.Scan(&o.ID, &o.Number, &o.Status, &o.Buyer, &o.Partner, &o.Product, &o.TotalCents, &o.MarginCents, &o.RefundedCents, &o.PlacedAt)
	return o, err
}

func (r OrderRepo) List(ctx context.Context, q admin.ListQuery) (admin.Page[Order], error) {
	a := &sqlArgs{d: r.Dialect}
	where := r.where(ctx, a, q.Search, q.Filters...)
	var total int64
	if err := r.DB.QueryRowContext(ctx, "SELECT count(*) FROM orders o"+where, a.args...).Scan(&total); err != nil {
		return admin.Page[Order]{}, err
	}
	var order []string
	for _, s := range q.Sort {
		if col, ok := orderSorts[s.Key]; ok {
			if s.Desc {
				col += " DESC"
			}
			order = append(order, col)
		}
	}
	order = append(order, "o.id")
	query := "SELECT " + orderCols + " FROM orders o JOIN products p ON p.id = o.product_id" + where +
		" ORDER BY " + strings.Join(order, ", ") + " LIMIT " + a.add(q.PerPage) + " OFFSET " + a.add(q.Offset())
	rows, err := r.DB.QueryContext(ctx, query, a.args...)
	if err != nil {
		return admin.Page[Order]{}, err
	}
	defer rows.Close()
	var items []Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return admin.Page[Order]{}, err
		}
		items = append(items, o)
	}
	if err := rows.Err(); err != nil {
		return admin.Page[Order]{}, err
	}
	return admin.NewPage(items, q, total), nil
}

func (r OrderRepo) Find(ctx context.Context, id string) (Order, error) {
	a := &sqlArgs{d: r.Dialect}
	where := r.where(ctx, a, "")
	cond := " WHERE "
	if where != "" {
		cond = where + " AND "
	}
	o, err := scanOrder(r.DB.QueryRowContext(ctx, "SELECT "+orderCols+" FROM orders o JOIN products p ON p.id = o.product_id"+cond+"o.id = "+a.add(id), a.args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Order{}, admin.ErrNotFound
	}
	return o, err
}

var orderStatus = []admin.Option{
	admin.Opt("paid", "Paid").Tone(admin.Info),
	admin.Opt("shipped", "Shipped").Tone(admin.Success),
	admin.Opt("refunded", "Refunded").Tone(admin.Danger),
}

// OrderResource lists and shows orders; margins need order:see-margin.
// lines manages the order's lines; refunds are queued to the gateway.
func OrderResource(repo OrderRepo, lines *admin.Resource[OrderLine, int64]) *admin.Resource[Order, string] {
	return admin.NewResource("orders", repo, admin.Labels("Order", "Orders"), admin.Icon("receipt"),
		admin.InGroup("Commerce"), admin.Kind("order"), admin.DefaultSort("placed_at", true), admin.PerPage(10, 10, 25)).
		Key(func(o *Order) string { return o.ID }).
		Title(func(o *Order) string { return "#" + o.Number }).
		Subtitle(func(o *Order) string { return o.Buyer }).
		Fields(
			admin.Text("number", admin.Get(func(o *Order) string { return o.Number })).Sortable().Searchable(),
			admin.Status("status", admin.Get(func(o *Order) string { return o.Status }), orderStatus...),
			admin.Text("buyer", admin.Get(func(o *Order) string { return o.Buyer })).Searchable(),
			admin.Text("product", admin.Get(func(o *Order) string { return o.Product })),
			admin.Money("total", admin.Get(func(o *Order) int64 { return o.TotalCents }), "USD").Sortable(),
			admin.Money("refunded", admin.Get(func(o *Order) int64 { return o.RefundedCents }), "USD").HideFromIndex(),
			admin.Money("margin", admin.Get(func(o *Order) int64 { return o.MarginCents }), "USD").Can("order:see-margin").Sensitive(),
			admin.DateTime("placed_at", admin.Get(func(o *Order) time.Time { return o.PlacedAt })).Sortable(),
		).
		Filters(
			admin.FilterSelect("status", "Status", orderStatus...).Multiple(),
			admin.FilterDateRange("placed", "Placed"),
		).
		Lenses(admin.Lens("refunded", "Refunded", admin.FilterPreset("status", "refunded"))).
		Relations(admin.HasManyVia[string]("lines", lines).Label("Lines")).
		Actions(refund())
}
