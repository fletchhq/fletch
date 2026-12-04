package shop

import (
	"context"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/nock"
)

// liveOrders are the orders that count toward revenue: every order but
// voided ones.
func liveOrders() *nock.SelectQuery {
	return nock.Select().From(Orders).Where(OrderStatus.Neq("voided"))
}

type statusCount struct {
	Status string `db:"status"`
	N      int64  `db:"n"`
}

type recentOrder struct {
	ID         string    `db:"id"`
	Number     string    `db:"number"`
	Buyer      string    `db:"buyer"`
	Status     string    `db:"status"`
	TotalCents int64     `db:"total_cents"`
	PlacedAt   time.Time `db:"placed_at"`
}

// Dashboard is the back office's overview: revenue, orders, and
// unfulfilled orders with their change, revenue per day, orders by
// status, and the latest orders.
func Dashboard() admin.PanelOption {
	usd := admin.FormatMoney("USD")
	revenue := admin.ValueMetric("revenue", "Gross revenue", admin.SumOf(liveOrders(), OrderTotal, OrderPlacedAt)).Format(usd)
	orders := admin.ValueMetric("orders", "Orders", admin.CountOf(liveOrders(), OrderPlacedAt))
	unfulfilled := admin.ValueMetric("unfulfilled", "Unfulfilled", admin.CountOf(nock.Select().From(Orders).Where(OrderStatus.Eq("paid")), OrderPlacedAt)).
		LowerIsBetter().Link("/admin/orders?lens=to-fulfill", "Open")
	refunded := admin.ValueMetric("refunded", "Refunded", admin.SumOf(nock.Select().From(Orders), OrderRefunded, OrderPlacedAt)).Format(usd).LowerIsBetter()
	trend := admin.TrendMetric("revenue_per_day", "Revenue", admin.TrendOf(liveOrders(), OrderPlacedAt, OrderTotal, admin.Day)).
		Format(usd).Bars().Width(2)
	byStatus := admin.PartitionMetric("orders_by_status", "Orders by status", func(ctx context.Context, r admin.Range) ([]admin.Slice, error) {
		rows, err := nock.All[statusCount](ctx, admin.Exec(ctx), nock.Select(OrderStatus, nock.As(nock.CountAll(), "n")).From(Orders).
			Where(OrderPlacedAt.Gte(r.From.UTC()), OrderPlacedAt.Lt(r.To.UTC())).GroupBy(OrderStatus).OrderBy(nock.Desc(nock.Raw("2"))))
		if err != nil {
			return nil, err
		}
		tones := map[string]admin.Tone{"paid": admin.Warning}
		label := map[string]string{"paid": "Awaiting fulfillment", "shipped": "Shipped", "refunded": "Refunded", "voided": "Voided"}
		out := make([]admin.Slice, 0, len(rows))
		for _, row := range rows {
			out = append(out, admin.Slice{Label: label[row.Status], Value: row.N, Tone: tones[row.Status]})
		}
		return out, nil
	}).Stacked().Width(2)
	recent := admin.TableWidget("recent_orders", "Recent orders", func(ctx context.Context) ([]recentOrder, error) {
		return nock.All[recentOrder](ctx, admin.Exec(ctx), nock.Select(OrderID, OrderNumber, OrderBuyer, OrderStatus, OrderTotal, OrderPlacedAt).
			From(Orders).OrderBy(OrderPlacedAt.Desc()).Limit(8))
	},
		admin.Column[recentOrder]{Label: "Order", Cell: func(o *recentOrder) string { return "#" + o.Number }, Link: func(o *recentOrder) string { return "/admin/orders/" + o.ID }},
		admin.Column[recentOrder]{Label: "Customer", Cell: func(o *recentOrder) string { return o.Buyer }},
		admin.Column[recentOrder]{Label: "Status", Cell: func(o *recentOrder) string { return o.Status }},
		admin.Column[recentOrder]{Label: "Total", Numeric: true, Cell: func(o *recentOrder) string { return usd(o.TotalCents) }},
		admin.Column[recentOrder]{Label: "Placed", Numeric: true, Cell: func(o *recentOrder) string { return o.PlacedAt.UTC().Format("Jan 2, 3:04 PM") }},
	).Width(4).Link("/admin/orders", "View all orders")
	return admin.WithDashboard(revenue, orders, unfulfilled, refunded, trend, byStatus, recent)
}
