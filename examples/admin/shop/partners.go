package shop

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
)

// errNoPartner denies a partner-panel subject without a partner attribute.
var errNoPartner = errors.New("shop: the subject has no partner")

// partnerOf is the partner the subject belongs to.
func partnerOf(ctx context.Context) (string, error) {
	s, _ := rbac.SubjectFrom(ctx)
	if p, ok := s.Attrs["partner"].(string); ok && p != "" {
		return p, nil
	}
	return "", errNoPartner
}

// partnerScope restricts a table to the subject's partner through col.
func partnerScope(col nock.Col[string]) admin.NockOption {
	return admin.Scope(func(ctx context.Context) (nock.Expr, error) {
		p, err := partnerOf(ctx)
		if err != nil {
			return nil, err
		}
		return col.Eq(p), nil
	})
}

// partnerRevenue is the subject's own order revenue, so partners compare
// periods without seeing anyone else's numbers.
func partnerRevenue() *admin.Metric {
	sum := func(ctx context.Context, r admin.Range) (int64, error) {
		p, err := partnerOf(ctx)
		if err != nil {
			return 0, err
		}
		return nock.Scalar[int64](ctx, admin.Exec(ctx), nock.Select(nock.As(nock.Raw("COALESCE(SUM(total_cents), 0)"), "v")).From(Orders).
			Where(OrderPartner.Eq(p), OrderStatus.Neq("voided"), OrderPlacedAt.Gte(r.From.UTC()), OrderPlacedAt.Lt(r.To.UTC())))
	}
	return admin.ValueMetric("my_revenue", "Your order revenue", func(ctx context.Context, r admin.Range) (admin.ValueResult, error) {
		cur, err := sum(ctx, r)
		if err != nil {
			return admin.ValueResult{}, err
		}
		prev, err := sum(ctx, r.Previous())
		return admin.ValueResult{Current: cur, Previous: prev}, err
	}).Format(admin.FormatMoney("USD"))
}

// NewPartnerPanel is the partner portal at /partners: each partner sees
// its own orders, payout lines, and profile, and nothing of any other
// partner. Margins and uplines stay hidden: partners hold neither
// order:see-margin nor partner:see-upline.
func NewPartnerPanel(db *sql.DB, d nock.Dialect, opts ...admin.PanelOption) (*admin.Panel, error) {
	pol, err := Policy()
	if err != nil {
		return nil, err
	}
	base := []admin.PanelOption{
		admin.WithBrand(admin.Brand{Name: "BioTide Partners"}),
		admin.WithPolicy(pol),
		admin.WithTxAudit(admin.SQLAudit),
		admin.WithNav(admin.Group("Commerce", "shopping-cart"), admin.Group("Partners", "handshake")),
		admin.WithDashboard(partnerRevenue()),
	}
	p := admin.New("partners", append(base, opts...)...)
	plans := PlanResource()
	lines := PayoutLineResource(partnerScope(PayoutLineWho))
	profile := partnerResource(readOnly[Partner, string]{admin.NockRepo[Partner](Partners, PartnerID, partnerScope(PartnerID))}, plans, lines)
	payoutLineFields(lines, profile)
	orderLines := OrderLineResource(OrderLineRepo{DB: db, Dialect: d})
	if err := p.Register(
		OrderResource(OrderRepo{DB: db, Dialect: d}, orderLines),
		orderLines,
		profile,
		plans,
		lines,
	); err != nil {
		return nil, fmt.Errorf("shop: partner panel: %w", err)
	}
	return p, nil
}
