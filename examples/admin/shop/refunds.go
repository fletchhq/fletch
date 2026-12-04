package shop

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/quiver"
)

var (
	Refunds      = nock.T("refunds")
	RefundOrder  = nock.NewCol[string]("refunds", "order_id")
	RefundRun    = nock.NewCol[string]("refunds", "run_id")
	RefundAmount = nock.NewCol[int64]("refunds", "amount_cents")
	RefundReason = nock.NewCol[string]("refunds", "reason")
	RefundState  = nock.NewCol[string]("refunds", "state")
	RefundRef    = nock.NewCol[string]("refunds", "gateway_ref")
)

// Gateway returns money to a buyer. key is the admin run ID, so a retried
// job refunds once.
type Gateway interface {
	Refund(ctx context.Context, key, orderID string, cents int64) (ref string, err error)
}

// MemoryGateway is a Gateway that keeps refunds in memory, deduplicated by
// key. Fail makes the next call fail.
type MemoryGateway struct {
	mu    sync.Mutex
	calls map[string]int64
	Fail  error
}

func (g *MemoryGateway) Refund(_ context.Context, key, orderID string, cents int64) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.Fail; err != nil {
		g.Fail = nil
		return "", err
	}
	if g.calls == nil {
		g.calls = map[string]int64{}
	}
	if _, ok := g.calls[key]; !ok {
		g.calls[key] = cents
	}
	return "re_" + key[:min(8, len(key))], nil
}

// Refunded returns the total refunded through the gateway and the number of
// distinct refunds.
func (g *MemoryGateway) Refunded() (cents int64, n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.calls {
		cents += c
	}
	return cents, len(g.calls)
}

// RefundJob asks the gateway to return a refund recorded by the refund
// action.
type RefundJob struct {
	Run    string `json:"run"`
	Order  string `json:"order"`
	Amount int64  `json:"amount"`
}

func (RefundJob) Kind() string { return "shop.refund" }

// RegisterJobs registers the shop's job handlers on q.
func RegisterJobs(q quiver.Queue, db nock.DB, gw Gateway) {
	quiver.Handle(q, func(ctx context.Context, j *quiver.Job[RefundJob]) error {
		admin.Progress(ctx, 0, 2, "Calling the gateway")
		ref, err := gw.Refund(ctx, j.Args.Run, j.Args.Order, j.Args.Amount)
		if err != nil {
			return err
		}
		admin.Progress(ctx, 1, 2, "Recording the settlement")
		if _, err := nock.Exec(ctx, db, nock.Update(Refunds).Set(RefundState.Set("settled"), RefundRef.Set(ref)).Where(RefundRun.Eq(j.Args.Run))); err != nil {
			return err
		}
		admin.Progress(ctx, 2, 2, "Settled")
		return nil
	})
}

// RefundInput is the dialog of the refund action.
type RefundInput struct {
	Amount int64
	Reason string
}

// refund records a refund and lowers the order's refundable balance in the
// panel's transaction, then queues the gateway call. The balance is checked
// in Validate and again by the guarded UPDATE, so two refunds racing for
// the last dollars cannot both pass.
func refund() admin.ActionDef[Order, string] {
	return admin.Action[Order, string, RefundInput]("refund", "Refund").
		When(func(_ context.Context, o *Order) bool { return o.RefundedCents < o.TotalCents }).
		Form(
			admin.InMoney("amount", func(in *RefundInput) *int64 { return &in.Amount }, "USD").Required().AuditValue(),
			admin.InTextarea("reason", func(in *RefundInput) *string { return &in.Reason }).MaxLen(200),
		).
		Validate(func(_ context.Context, rows []*Order, in *RefundInput) error {
			o := rows[0]
			left := o.TotalCents - o.RefundedCents
			switch {
			case in.Amount <= 0:
				return admin.FieldError("amount", "must be more than zero")
			case in.Amount > left:
				return admin.FieldError("amount", fmt.Sprintf("is more than the $%d.%02d left to refund", left/100, left%100))
			}
			return nil
		}).
		Confirm("Refund this order?", "The payment gateway returns the money to the buyer.").Destructive().Transactional().
		JobKind(RefundJob{}.Kind()).
		Queue(func(ctx context.Context, ids []string, in RefundInput, run admin.RunInfo) (quiver.JobArgs, error) {
			id := ids[0]
			ex := admin.Exec(ctx)
			res, err := nock.Exec(ctx, ex, nock.Update(Orders).
				Set(
					OrderRefunded.SetExpr(nock.Raw("refunded_cents + ?", in.Amount)),
					OrderStatus.SetExpr(nock.Raw("CASE WHEN refunded_cents + ? >= total_cents THEN 'refunded' ELSE status END", in.Amount)),
				).
				Where(OrderID.Eq(id), nock.Raw("refunded_cents + ? <= total_cents", in.Amount)))
			if err != nil {
				return nil, err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return nil, admin.FieldError("amount", "is more than is left to refund")
			}
			if _, err := nock.Exec(ctx, ex, nock.Insert(Refunds).Values(
				RefundOrder.Set(id), RefundRun.Set(run.ID), RefundAmount.Set(in.Amount), RefundReason.Set(strings.TrimSpace(in.Reason)),
			)); err != nil {
				return nil, err
			}
			return RefundJob{Run: run.ID, Order: id, Amount: in.Amount}, nil
		})
}

var (
	OrderLines  = nock.T("order_lines")
	LineID      = nock.NewCol[int64]("order_lines", "id")
	LineOrder   = nock.NewCol[string]("order_lines", "order_id")
	LineProduct = nock.NewCol[int64]("order_lines", "product_id")
	LineQty     = nock.NewCol[int64]("order_lines", "qty")
	LineUnit    = nock.NewCol[int64]("order_lines", "unit_cents")
)

// OrderLine is a line of an order with its product's name.
type OrderLine struct {
	ID, Qty, UnitCents int64
	OrderID, Product   string
}

// OrderLineRepo is a read-only repository of order lines in plain SQL. It
// lists the lines of the parent order the "lines" relation names, inside
// the subject's partner scope.
type OrderLineRepo struct {
	DB      *sql.DB
	Dialect nock.Dialect
}

const lineCols = `l.id, l.order_id, p.name, l.qty, l.unit_cents`
const lineFrom = ` FROM order_lines l JOIN orders o ON o.id = l.order_id JOIN products p ON p.id = l.product_id`

func (r OrderLineRepo) where(ctx context.Context, a *sqlArgs, parent *admin.ParentRef) string {
	var conds []string
	if s, _ := rbac.SubjectFrom(ctx); s.Attrs["partner"] != nil {
		conds = append(conds, "o.partner = "+a.add(fmt.Sprint(s.Attrs["partner"])))
	}
	if parent != nil {
		conds = append(conds, "l.order_id = "+a.add(fmt.Sprint(parent.ID)))
	}
	if len(conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(conds, " AND ")
}

func scanLine(s interface{ Scan(...any) error }) (OrderLine, error) {
	var l OrderLine
	err := s.Scan(&l.ID, &l.OrderID, &l.Product, &l.Qty, &l.UnitCents)
	return l, err
}

func (r OrderLineRepo) List(ctx context.Context, q admin.ListQuery) (admin.Page[OrderLine], error) {
	a := &sqlArgs{d: r.Dialect}
	where := r.where(ctx, a, q.Parent)
	var total int64
	if err := r.DB.QueryRowContext(ctx, "SELECT count(*)"+lineFrom+where, a.args...).Scan(&total); err != nil {
		return admin.Page[OrderLine]{}, err
	}
	rows, err := r.DB.QueryContext(ctx, "SELECT "+lineCols+lineFrom+where+" ORDER BY l.id LIMIT "+a.add(q.PerPage)+" OFFSET "+a.add(q.Offset()), a.args...)
	if err != nil {
		return admin.Page[OrderLine]{}, err
	}
	defer rows.Close()
	var items []OrderLine
	for rows.Next() {
		l, err := scanLine(rows)
		if err != nil {
			return admin.Page[OrderLine]{}, err
		}
		items = append(items, l)
	}
	if err := rows.Err(); err != nil {
		return admin.Page[OrderLine]{}, err
	}
	return admin.NewPage(items, q, total), nil
}

func (r OrderLineRepo) Find(ctx context.Context, id int64) (OrderLine, error) {
	a := &sqlArgs{d: r.Dialect}
	where := r.where(ctx, a, nil)
	cond := " WHERE "
	if where != "" {
		cond = where + " AND "
	}
	l, err := scanLine(r.DB.QueryRowContext(ctx, "SELECT "+lineCols+lineFrom+cond+"l.id = "+a.add(id), a.args...))
	if errors.Is(err, sql.ErrNoRows) {
		return OrderLine{}, admin.ErrNotFound
	}
	return l, err
}

// OrderLineResource shows order lines; it is reached from an order.
func OrderLineResource(repo OrderLineRepo) *admin.Resource[OrderLine, int64] {
	return admin.NewResource("order_lines", repo, admin.Labels("Order line", "Order lines"), admin.Icon("receipt"),
		admin.InGroup("Commerce"), admin.Kind("order_line"), admin.Hidden()).
		Key(func(l *OrderLine) int64 { return l.ID }).
		Title(func(l *OrderLine) string { return l.Product }).
		Fields(
			admin.Text("product", admin.Get(func(l *OrderLine) string { return l.Product })),
			admin.Number("qty", admin.Get(func(l *OrderLine) int64 { return l.Qty })).Label("Quantity"),
			admin.Money("unit", admin.Get(func(l *OrderLine) int64 { return l.UnitCents }), "USD").Label("Unit price"),
			admin.Money("line_total", admin.Get(func(l *OrderLine) int64 { return l.UnitCents * l.Qty }), "USD").Label("Line total"),
		)
}
