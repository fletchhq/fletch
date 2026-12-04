package shop

import (
	"context"
	"errors"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/ui"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/nock"
)

var usd = admin.FormatMoney("USD")

var providers = []string{"ShipBob", "Flexport"}

var stages = []string{"submitted", "packed", "shipped"}

// liveCtx is the Live context of an action, for Notify and Redirect.
func liveCtx(ctx context.Context) *live.Ctx {
	c, _ := ctx.(*live.Ctx)
	return c
}

// StartFulfillment hands an order to a provider.
type StartFulfillment struct {
	Provider string `form:"provider"`
}

func (*StartFulfillment) Authorize(ctx context.Context) error {
	return admin.Require(ctx, "order:fulfill")
}

// AdvanceFulfillment moves the latest fulfillment to its next stage.
type AdvanceFulfillment struct{}

func (*AdvanceFulfillment) Authorize(ctx context.Context) error {
	return admin.Require(ctx, "order:fulfill")
}

// FulfillmentRow is one fulfillment as the page shows it.
type FulfillmentRow struct {
	ID                        int64
	Provider, Status, Created string
}

// FulfillmentPage is the record page of an order's fulfillment: its
// hand-offs to providers and the stage of the latest one.
type FulfillmentPage struct {
	orders     *admin.Resource[Order, string]
	id         string
	Number     string
	Buyer      string
	Status     string
	Total      string
	Rows       []FulfillmentRow
	Stage      int
	StageText  string
	Providers  []string
	CanStart   bool
	CanAdvance bool
	Error      string
}

func (v *FulfillmentPage) Mount(c *live.Ctx) error {
	o, err := admin.CurrentRecord(c, v.orders)
	if err != nil {
		return err
	}
	v.id, v.Providers = o.ID, providers
	return v.load(c)
}

func (v *FulfillmentPage) load(ctx context.Context) error {
	o, err := nock.One[struct {
		Number string `db:"number"`
		Buyer  string `db:"buyer"`
		Status string `db:"status"`
		Total  int64  `db:"total_cents"`
	}](ctx, admin.Exec(ctx), nock.Select(OrderNumber, OrderBuyer, OrderStatus, OrderTotal).From(Orders).Where(OrderID.Eq(v.id)))
	if err != nil {
		return err
	}
	v.Number, v.Buyer, v.Status, v.Total = o.Number, o.Buyer, o.Status, usd(o.Total)
	rows, err := nock.All[Fulfillment](ctx, admin.Exec(ctx), nock.Select().From(Fulfillments).Where(FulfillmentOrder.Eq(v.id)).OrderBy(FulfillmentID.Desc()))
	if err != nil {
		return err
	}
	v.Rows = v.Rows[:0]
	for _, r := range rows {
		v.Rows = append(v.Rows, FulfillmentRow{ID: r.ID, Provider: r.Provider, Status: r.Status, Created: r.CreatedAt.UTC().Format("Jan 2, 3:04 PM")})
	}
	v.Stage, v.StageText = 0, "Not started"
	if len(rows) > 0 {
		v.Stage = slices.Index(stages, rows[0].Status) + 1
		v.StageText = strings.ToUpper(rows[0].Status[:1]) + rows[0].Status[1:] + " with " + rows[0].Provider
	}
	v.CanStart = o.Status == "paid" && len(rows) == 0
	v.CanAdvance = len(rows) > 0 && v.Stage < len(stages)
	return nil
}

func (v *FulfillmentPage) progress() ui.Progress {
	return ui.Progress{Label: "Fulfillment", Value: v.Stage, Max: len(stages), Note: v.StageText}
}

func (v *FulfillmentPage) Start(ctx context.Context, in *StartFulfillment) error {
	v.Error = ""
	if !slices.Contains(providers, in.Provider) {
		v.Error = "Pick a provider."
		return nil
	}
	err := admin.Tx(ctx, func(ctx context.Context, _ any) error {
		ex := admin.Exec(ctx)
		n, err := nock.Count(ctx, ex, nock.Select().From(Fulfillments).Where(FulfillmentOrder.Eq(v.id)))
		if err != nil || n > 0 {
			return errors.Join(err, errors.New("this order was already handed off"))
		}
		if _, err := nock.Exec(ctx, ex, nock.Insert(Fulfillments).Values(FulfillmentOrder.Set(v.id), FulfillmentVia.Set(in.Provider),
			FulfillmentStatus.Set("submitted"), FulfillmentCreated.Set(time.Now().UTC().Truncate(time.Second)))); err != nil {
			return err
		}
		return admin.Audit(ctx, "admin.order.fulfill", "order/"+v.id, map[string]any{"provider": in.Provider})
	})
	if err != nil {
		v.Error = err.Error()
		return nil
	}
	if err := v.load(ctx); err != nil {
		return err
	}
	return admin.Notify(liveCtx(ctx), admin.Success, "Sent #"+v.Number+" to "+in.Provider)
}

func (v *FulfillmentPage) Advance(ctx context.Context, _ *AdvanceFulfillment) error {
	v.Error = ""
	err := admin.Tx(ctx, func(ctx context.Context, _ any) error {
		ex := admin.Exec(ctx)
		f, err := nock.One[Fulfillment](ctx, ex, nock.Select().From(Fulfillments).Where(FulfillmentOrder.Eq(v.id)).OrderBy(FulfillmentID.Desc()).Limit(1))
		if err != nil {
			return err
		}
		i := slices.Index(stages, f.Status)
		if i < 0 || i == len(stages)-1 {
			return errors.New("this fulfillment is complete")
		}
		next := stages[i+1]
		if _, err := nock.Exec(ctx, ex, nock.Update(Fulfillments).Set(FulfillmentStatus.Set(next)).Where(FulfillmentID.Eq(f.ID))); err != nil {
			return err
		}
		if next == "shipped" {
			if _, err := nock.Exec(ctx, ex, nock.Update(Orders).Set(OrderStatus.Set("shipped")).Where(OrderID.Eq(v.id), OrderStatus.Eq("paid"))); err != nil {
				return err
			}
		}
		return admin.Audit(ctx, "admin.order.fulfillment", "order/"+v.id, map[string]any{"status": next})
	})
	if err != nil {
		v.Error = err.Error()
		return nil
	}
	if err := v.load(ctx); err != nil {
		return err
	}
	return admin.Notify(liveCtx(ctx), admin.Info, "Fulfillment: "+v.StageText)
}

// PickPeriod previews a commission period.
type PickPeriod struct {
	Period string `form:"period"`
}

func (*PickPeriod) Authorize(ctx context.Context) error { return admin.Require(ctx, "payout:create") }

// CreateRun records the previewed period as a run pending approval.
type CreateRun struct {
	Period string `form:"period"`
}

func (*CreateRun) Authorize(ctx context.Context) error { return admin.Require(ctx, "payout:create") }

// PreviewRow is one partner's line of a preview.
type PreviewRow struct {
	Partner, Orders, Amount, Hold string
}

// CommissionRunPage previews a period's partner commissions and creates a
// run for a second person to approve.
type CommissionRunPage struct {
	Periods []string
	Period  string
	Rows    []PreviewRow
	Total   string
	Error   string
}

func (v *CommissionRunPage) Mount(c *live.Ctx) error {
	ps, err := (Payouts{}).Periods(c, admin.Exec(c))
	if err != nil {
		return err
	}
	v.Periods = ps
	if len(ps) > 0 {
		v.Period = ps[0]
	}
	return nil
}

func (v *CommissionRunPage) Preview(ctx context.Context, in *PickPeriod) error {
	v.Error, v.Rows, v.Total = "", nil, ""
	if !slices.Contains(v.Periods, in.Period) {
		v.Error = "Pick a period with orders."
		return nil
	}
	v.Period = in.Period
	lines, err := (Payouts{}).Preview(ctx, admin.Exec(ctx), in.Period)
	if err != nil {
		return err
	}
	var total int64
	for _, l := range lines {
		v.Rows = append(v.Rows, PreviewRow{Partner: l.Partner, Orders: usd(l.OrdersCents), Amount: usd(l.AmountCents), Hold: l.Hold})
		if l.Hold == "" {
			total += l.AmountCents
		}
	}
	v.Total = usd(total)
	return nil
}

func (v *CommissionRunPage) Create(ctx context.Context, in *CreateRun) error {
	v.Error = ""
	if !slices.Contains(v.Periods, in.Period) {
		v.Error = "Pick a period with orders."
		return nil
	}
	var id string
	err := admin.Tx(ctx, func(ctx context.Context, _ any) error {
		var err error
		if id, err = (Payouts{}).Create(ctx, admin.Exec(ctx), in.Period, admin.Actor(ctx)); err != nil {
			return err
		}
		return admin.Audit(ctx, "admin.payout.create", "payout/"+id, map[string]any{"period": in.Period})
	})
	if err != nil {
		return err
	}
	if c := liveCtx(ctx); c != nil {
		return c.Redirect("/admin/payout_runs/" + id)
	}
	return nil
}

var previewCols = []ui.Column{{Label: "Partner"}, {Label: "Orders", Numeric: true}, {Label: "Commission", Numeric: true}, {Label: "Hold"}}

var fulfillmentCols = []ui.Column{{Label: "Provider"}, {Label: "Status"}, {Label: "Created"}}

// SaveSettings is the settings form.
type SaveSettings struct {
	StoreName    string `form:"store_name"`
	SupportEmail string `form:"support_email"`
	RefundWindow string `form:"refund_window_days"`
}

func (*SaveSettings) Authorize(ctx context.Context) error {
	return admin.Require(ctx, "settings:update")
}

// SettingsPage edits the store settings; every save is audited in its
// transaction with the names of the settings it changed.
type SettingsPage struct {
	StoreName    string
	SupportEmail string
	RefundWindow string
	CanEdit      bool
	Errors       map[string]string
}

func (v *SettingsPage) Mount(c *live.Ctx) error {
	v.CanEdit = admin.Require(c, "settings:update") == nil
	return v.load(c)
}

func (v *SettingsPage) load(ctx context.Context) error {
	var err error
	for key, dst := range map[string]*string{"store_name": &v.StoreName, "support_email": &v.SupportEmail, "refund_window_days": &v.RefundWindow} {
		if *dst, err = Setting(ctx, admin.Exec(ctx), key); err != nil {
			return err
		}
	}
	return nil
}

func (v *SettingsPage) errorOf(field string) string { return v.Errors[field] }

func (v *SettingsPage) Save(ctx context.Context, in *SaveSettings) error {
	v.Errors = map[string]string{}
	in.StoreName = strings.TrimSpace(in.StoreName)
	if in.StoreName == "" || len(in.StoreName) > 80 {
		v.Errors["store_name"] = "Enter a name of 1 to 80 characters."
	}
	if _, err := mail.ParseAddress(in.SupportEmail); err != nil || strings.ContainsAny(in.SupportEmail, "<> ") {
		v.Errors["support_email"] = "Enter an email address."
	}
	if n, err := strconv.Atoi(in.RefundWindow); err != nil || n < 0 || n > 365 {
		v.Errors["refund_window_days"] = "Enter a number of days from 0 to 365."
	}
	if len(v.Errors) > 0 {
		return nil
	}
	want := map[string]string{"store_name": in.StoreName, "support_email": in.SupportEmail, "refund_window_days": in.RefundWindow}
	err := admin.Tx(ctx, func(ctx context.Context, _ any) error {
		var changed []string
		for _, key := range []string{"store_name", "support_email", "refund_window_days"} {
			old, err := Setting(ctx, admin.Exec(ctx), key)
			if err != nil {
				return err
			}
			if old == want[key] {
				continue
			}
			changed = append(changed, key)
			if _, err := nock.Exec(ctx, admin.Exec(ctx), nock.Update(Settings).Set(SettingValue.Set(want[key])).Where(SettingKey.Eq(key))); err != nil {
				return err
			}
		}
		if len(changed) == 0 {
			return nil
		}
		return admin.Audit(ctx, "admin.settings.update", "settings", map[string]any{"changed": changed})
	})
	if err != nil {
		return err
	}
	if err := v.load(ctx); err != nil {
		return err
	}
	return admin.Notify(liveCtx(ctx), admin.Success, "Settings saved")
}
