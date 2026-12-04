package shop

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/quiver"
)

// bioTideSchema is the DDL of the partner, payout, fulfillment, and
// settings tables. The payout_runs CHECK is the database half of the
// two-person rule: no run can be approved by the person who created it.
func bioTideSchema(d nock.Dialect) string {
	id, ts, num := "INTEGER PRIMARY KEY AUTOINCREMENT", "TIMESTAMP", "INTEGER"
	if d == nock.Postgres {
		id, ts, num = "bigserial PRIMARY KEY", "timestamptz", "bigint"
	}
	return `
CREATE TABLE plans (slug TEXT PRIMARY KEY, name TEXT NOT NULL, rate_bp ` + num + ` NOT NULL CHECK (rate_bp BETWEEN 0 AND 10000), margin_bp ` + num + ` NOT NULL DEFAULT 0);
CREATE TABLE partners (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  plan TEXT NOT NULL REFERENCES plans(slug),
  status TEXT NOT NULL DEFAULT 'active',
  upline TEXT NOT NULL DEFAULT '',
  w9_on_file BOOLEAN NOT NULL DEFAULT false
);
CREATE TABLE payout_runs (
  id TEXT PRIMARY KEY,
  period TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('pending_approval', 'approved', 'paid')),
  total_cents ` + num + ` NOT NULL,
  created_by TEXT NOT NULL,
  approved_by TEXT NOT NULL DEFAULT '',
  created_at ` + ts + ` NOT NULL,
  CHECK (approved_by = '' OR approved_by <> created_by)
);
CREATE TABLE payout_lines (
  id ` + id + `,
  run_id TEXT NOT NULL REFERENCES payout_runs(id),
  partner_id TEXT NOT NULL REFERENCES partners(id),
  amount_cents ` + num + ` NOT NULL,
  posted BOOLEAN NOT NULL DEFAULT false
);
CREATE TABLE fulfillments (
  id ` + id + `,
  order_id TEXT NOT NULL REFERENCES orders(id),
  provider TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('submitted', 'packed', 'shipped')),
  created_at ` + ts + ` NOT NULL
);
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`
}

var (
	Plans      = nock.T("plans")
	PlanSlug   = nock.NewCol[string]("plans", "slug")
	PlanName   = nock.NewCol[string]("plans", "name")
	PlanRate   = nock.NewCol[int64]("plans", "rate_bp")
	PlanMargin = nock.NewCol[int64]("plans", "margin_bp")

	Partners       = nock.T("partners")
	PartnerID      = nock.NewCol[string]("partners", "id")
	PartnerName    = nock.NewCol[string]("partners", "name")
	PartnerPlan    = nock.NewCol[string]("partners", "plan")
	PartnerStatus  = nock.NewCol[string]("partners", "status")
	PartnerUpline  = nock.NewCol[string]("partners", "upline")
	PartnerW9      = nock.NewCol[bool]("partners", "w9_on_file")
	PayoutRuns     = nock.T("payout_runs")
	RunID          = nock.NewCol[string]("payout_runs", "id")
	RunPeriod      = nock.NewCol[string]("payout_runs", "period")
	RunStatus      = nock.NewCol[string]("payout_runs", "status")
	RunTotal       = nock.NewCol[int64]("payout_runs", "total_cents")
	RunCreatedBy   = nock.NewCol[string]("payout_runs", "created_by")
	RunApprovedBy  = nock.NewCol[string]("payout_runs", "approved_by")
	RunCreatedAt   = nock.NewCol[time.Time]("payout_runs", "created_at")
	PayoutLines    = nock.T("payout_lines")
	PayoutLineID   = nock.NewCol[int64]("payout_lines", "id")
	PayoutLineRun  = nock.NewCol[string]("payout_lines", "run_id")
	PayoutLineWho  = nock.NewCol[string]("payout_lines", "partner_id")
	PayoutLineAmt  = nock.NewCol[int64]("payout_lines", "amount_cents")
	PayoutLinePost = nock.NewCol[bool]("payout_lines", "posted")

	Fulfillments       = nock.T("fulfillments")
	FulfillmentID      = nock.NewCol[int64]("fulfillments", "id")
	FulfillmentOrder   = nock.NewCol[string]("fulfillments", "order_id")
	FulfillmentVia     = nock.NewCol[string]("fulfillments", "provider")
	FulfillmentStatus  = nock.NewCol[string]("fulfillments", "status")
	FulfillmentCreated = nock.NewCol[time.Time]("fulfillments", "created_at")

	Settings     = nock.T("settings")
	SettingKey   = nock.NewCol[string]("settings", "key")
	SettingValue = nock.NewCol[string]("settings", "value")
)

// Plan is a partner commission plan. Margin is BioTide's own cut and is
// shown only on the admin panel.
type Plan struct {
	Slug     string `db:"slug"`
	Name     string `db:"name"`
	RateBP   int64  `db:"rate_bp"`
	MarginBP int64  `db:"margin_bp"`
}

// Partner is a reseller clinic. Upline is who recruited it; partners never
// see each other's uplines or rates.
type Partner struct {
	ID       string `db:"id"`
	Name     string `db:"name"`
	Plan     string `db:"plan"`
	Status   string `db:"status"`
	Upline   string `db:"upline"`
	W9OnFile bool   `db:"w9_on_file"`
}

// PayoutRun is a commission run: created from a period's orders, approved
// by a second person, then posted to partner wallets.
type PayoutRun struct {
	ID         string    `db:"id"`
	Period     string    `db:"period"`
	Status     string    `db:"status"`
	TotalCents int64     `db:"total_cents"`
	CreatedBy  string    `db:"created_by"`
	ApprovedBy string    `db:"approved_by"`
	CreatedAt  time.Time `db:"created_at"`
}

// PayoutLine is one partner's amount in a run.
type PayoutLine struct {
	ID          int64  `db:"id"`
	RunID       string `db:"run_id"`
	PartnerID   string `db:"partner_id"`
	AmountCents int64  `db:"amount_cents"`
	Posted      bool   `db:"posted"`
}

// Fulfillment is one hand-off of an order to a fulfillment provider.
type Fulfillment struct {
	ID        int64     `db:"id"`
	OrderID   string    `db:"order_id"`
	Provider  string    `db:"provider"`
	Status    string    `db:"status"`
	CreatedAt time.Time `db:"created_at"`
}

// SeedBioTide inserts two plans, the north and south partners, a paid
// November run with a line for each, and the store settings.
func SeedBioTide(ctx context.Context, db nock.DB) error {
	for _, p := range []Plan{{"standard", "Standard", 1200, 2600}, {"premier", "Premier", 1800, 1900}} {
		if _, err := nock.Exec(ctx, db, nock.Insert(Plans).Values(PlanSlug.Set(p.Slug), PlanName.Set(p.Name), PlanRate.Set(p.RateBP), PlanMargin.Set(p.MarginBP))); err != nil {
			return err
		}
	}
	for _, p := range []Partner{
		{ID: "north", Name: "Northwind Clinic", Plan: "premier", Status: "active", Upline: "Upline Ursula Quill", W9OnFile: true},
		{ID: "south", Name: "Sable Wellness Co.", Plan: "standard", Status: "active", Upline: "Upline Victor Ash"},
	} {
		if _, err := nock.Exec(ctx, db, nock.Insert(Partners).Values(PartnerID.Set(p.ID), PartnerName.Set(p.Name), PartnerPlan.Set(p.Plan),
			PartnerStatus.Set(p.Status), PartnerUpline.Set(p.Upline), PartnerW9.Set(p.W9OnFile))); err != nil {
			return err
		}
	}
	paid := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	if _, err := nock.Exec(ctx, db, nock.Insert(PayoutRuns).Values(RunID.Set("pr-2026-11-1"), RunPeriod.Set("2026-11"), RunStatus.Set("paid"),
		RunTotal.Set(int64(1234500+777777)), RunCreatedBy.Set("max"), RunApprovedBy.Set("olive"), RunCreatedAt.Set(paid))); err != nil {
		return err
	}
	for _, l := range []PayoutLine{{PartnerID: "north", AmountCents: 1234500, Posted: true}, {PartnerID: "south", AmountCents: 777777, Posted: true}} {
		if _, err := nock.Exec(ctx, db, nock.Insert(PayoutLines).Values(PayoutLineRun.Set("pr-2026-11-1"), PayoutLineWho.Set(l.PartnerID),
			PayoutLineAmt.Set(l.AmountCents), PayoutLinePost.Set(l.Posted))); err != nil {
			return err
		}
	}
	for _, kv := range [][2]string{{"store_name", "Meridian Supply"}, {"support_email", "help@example.com"}, {"refund_window_days", "30"}} {
		if _, err := nock.Exec(ctx, db, nock.Insert(Settings).Values(SettingKey.Set(kv[0]), SettingValue.Set(kv[1]))); err != nil {
			return err
		}
	}
	return nil
}

// ErrSamePerson is the service half of the two-person rule.
var ErrSamePerson = errors.New("payouts: a run must be approved by someone other than its creator")

// ErrNotPending means the run is not waiting for approval.
var ErrNotPending = errors.New("payouts: the run is not pending approval")

// PreviewLine is one partner's share of a period, before a run exists.
type PreviewLine struct {
	PartnerID, Partner string
	OrdersCents        int64
	AmountCents        int64
	Hold               string
}

// Payouts is the commission service the admin pages call. It owns the
// two-person rule; the admin UI only hides what the service would refuse.
type Payouts struct{}

// Periods lists the months that have orders, newest first, as "2006-01".
func (Payouts) Periods(ctx context.Context, ex nock.Executor) ([]string, error) {
	type row struct {
		At time.Time `db:"placed_at"`
	}
	rows, err := nock.All[row](ctx, ex, nock.Select(OrderPlacedAt).From(Orders))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if p := r.At.UTC().Format("2006-01"); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	slices.Reverse(out)
	return out, nil
}

func periodRange(period string) (time.Time, time.Time, error) {
	from, err := time.Parse("2006-01", period)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("payouts: bad period %q", period)
	}
	return from, from.AddDate(0, 1, 0), nil
}

// Preview totals each partner's orders in period and applies its plan's
// rate. Partners without a W-9 are held.
func (Payouts) Preview(ctx context.Context, ex nock.Executor, period string) ([]PreviewLine, error) {
	from, to, err := periodRange(period)
	if err != nil {
		return nil, err
	}
	type row struct {
		ID     string `db:"id"`
		Name   string `db:"name"`
		Rate   int64  `db:"rate_bp"`
		W9     bool   `db:"w9_on_file"`
		Orders int64  `db:"orders_cents"`
	}
	sum := nock.Raw("(SELECT COALESCE(SUM(o.total_cents - o.refunded_cents), 0) FROM orders o WHERE o.partner = partners.id AND o.placed_at >= ? AND o.placed_at < ?)", from, to)
	rows, err := nock.All[row](ctx, ex, nock.Select(PartnerID, PartnerName, PlanRate, PartnerW9, nock.As(sum, "orders_cents")).
		From(Partners).Join(Plans, PlanSlug.EqCol(PartnerPlan)).Where(PartnerStatus.Eq("active")).OrderBy(PartnerName.Asc()))
	if err != nil {
		return nil, err
	}
	out := make([]PreviewLine, 0, len(rows))
	for _, r := range rows {
		l := PreviewLine{PartnerID: r.ID, Partner: r.Name, OrdersCents: r.Orders, AmountCents: r.Orders * r.Rate / 10000}
		if !r.W9 {
			l.Hold = "W-9 missing"
		}
		out = append(out, l)
	}
	return out, nil
}

// Create records a run for period, pending approval, with a line for each
// partner that is not held. It runs in the caller's transaction.
func (s Payouts) Create(ctx context.Context, ex nock.Executor, period, actor string) (string, error) {
	lines, err := s.Preview(ctx, ex, period)
	if err != nil {
		return "", err
	}
	n, err := nock.Count(ctx, ex, nock.Select().From(PayoutRuns).Where(RunPeriod.Eq(period)))
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("pr-%s-%d", period, n+1)
	var total int64
	for _, l := range lines {
		if l.Hold == "" {
			total += l.AmountCents
		}
	}
	if _, err := nock.Exec(ctx, ex, nock.Insert(PayoutRuns).Values(RunID.Set(id), RunPeriod.Set(period), RunStatus.Set("pending_approval"),
		RunTotal.Set(total), RunCreatedBy.Set(actor), RunCreatedAt.Set(time.Now().UTC().Truncate(time.Second)))); err != nil {
		return "", err
	}
	for _, l := range lines {
		if l.Hold != "" {
			continue
		}
		if _, err := nock.Exec(ctx, ex, nock.Insert(PayoutLines).Values(PayoutLineRun.Set(id), PayoutLineWho.Set(l.PartnerID), PayoutLineAmt.Set(l.AmountCents))); err != nil {
			return "", err
		}
	}
	return id, nil
}

// Approve marks a pending run approved by approver. It refuses the run's
// creator; the payout_runs CHECK refuses it again in the database.
func (Payouts) Approve(ctx context.Context, ex nock.Executor, runID, approver string) error {
	run, err := nock.One[PayoutRun](ctx, ex, nock.Select().From(PayoutRuns).Where(RunID.Eq(runID)))
	if err != nil {
		return err
	}
	switch {
	case run.Status != "pending_approval":
		return ErrNotPending
	case strings.EqualFold(run.CreatedBy, approver):
		return ErrSamePerson
	}
	res, err := nock.Exec(ctx, ex, nock.Update(PayoutRuns).Set(RunStatus.Set("approved"), RunApprovedBy.Set(approver)).
		Where(RunID.Eq(runID), RunStatus.Eq("pending_approval")))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotPending
	}
	return nil
}

// PostWallets posts an approved run's lines to partner wallets.
type PostWallets struct {
	Run string `json:"run"`
}

func (PostWallets) Kind() string { return "payouts.post_wallets" }

// RegisterPayoutJobs registers the wallet-posting job on q. It reports
// progress per partner and marks the run paid; a redelivered job skips the
// lines already posted.
func RegisterPayoutJobs(q quiver.Queue, db nock.DB) {
	quiver.Handle(q, func(ctx context.Context, j *quiver.Job[PostWallets]) error {
		type line struct {
			ID     int64  `db:"id"`
			Name   string `db:"name"`
			Posted bool   `db:"posted"`
		}
		lines, err := nock.All[line](ctx, db, nock.Select(PayoutLineID, PartnerName, PayoutLinePost).From(PayoutLines).
			Join(Partners, PartnerID.EqCol(PayoutLineWho)).Where(PayoutLineRun.Eq(j.Args.Run)).OrderBy(PayoutLineID.Asc()))
		if err != nil {
			return err
		}
		for i, l := range lines {
			admin.Progress(ctx, i, len(lines), "Posting "+l.Name)
			if !l.Posted {
				if _, err := nock.Exec(ctx, db, nock.Update(PayoutLines).Set(PayoutLinePost.Set(true)).Where(PayoutLineID.Eq(l.ID))); err != nil {
					return err
				}
			}
		}
		_, err = nock.Exec(ctx, db, nock.Update(PayoutRuns).Set(RunStatus.Set("paid")).Where(RunID.Eq(j.Args.Run), RunStatus.Eq("approved")))
		admin.Progress(ctx, len(lines), len(lines), "Posted")
		return err
	})
}

// readOnly hides a repository's writes, so the resource is list and view
// only while actions still run on it.
type readOnly[T any, ID comparable] struct{ r admin.Repository[T, ID] }

func (r readOnly[T, ID]) List(ctx context.Context, q admin.ListQuery) (admin.Page[T], error) {
	return r.r.List(ctx, q)
}

func (r readOnly[T, ID]) Find(ctx context.Context, id ID) (T, error) { return r.r.Find(ctx, id) }

// payoutLineRepo is a read-only repository of payout lines that lists
// the lines of the run or the partner it is reached from.
type payoutLineRepo struct {
	r *admin.NockRepository[PayoutLine, int64]
}

func (r payoutLineRepo) List(ctx context.Context, q admin.ListQuery) (admin.Page[PayoutLine], error) {
	if q.Parent != nil {
		id := fmt.Sprint(q.Parent.ID)
		switch q.Parent.Relation {
		case "lines":
			q.Where = append(q.Where, PayoutLineRun.Eq(id))
		case "payouts":
			q.Where = append(q.Where, PayoutLineWho.Eq(id))
		default:
			return admin.Page[PayoutLine]{}, fmt.Errorf("payout lines: unknown parent %q", q.Parent.Relation)
		}
	}
	return r.r.List(ctx, q)
}

func (r payoutLineRepo) Find(ctx context.Context, id int64) (PayoutLine, error) {
	return r.r.Find(ctx, id)
}

var runStatus = []admin.Option{
	admin.Opt("pending_approval", "Pending approval").Tone(admin.Warning),
	admin.Opt("approved", "Approved").Tone(admin.Info),
	admin.Opt("paid", "Paid").Tone(admin.Success),
}

// approveRun is the second person's approval. When hides it from the run's
// creator; the service and the database refuse the creator regardless.
func approveRun() admin.ActionDef[PayoutRun, string] {
	return admin.Action[PayoutRun, string, struct{}]("approve", "Approve").
		Can("payout:approve").
		When(func(ctx context.Context, r *PayoutRun) bool {
			return r.Status == "pending_approval" && !strings.EqualFold(r.CreatedBy, admin.Actor(ctx))
		}).
		Confirm("Approve this run?", "Approving posts every line to the partners' wallets.").Transactional().
		JobKind(PostWallets{}.Kind()).
		Queue(func(ctx context.Context, ids []string, _ struct{}, _ admin.RunInfo) (quiver.JobArgs, error) {
			if err := (Payouts{}).Approve(ctx, admin.Exec(ctx), ids[0], admin.Actor(ctx)); err != nil {
				return nil, err
			}
			return PostWallets{Run: ids[0]}, nil
		})
}

// PlanResource is CRUD over commission plans.
func PlanResource() *admin.Resource[Plan, string] {
	return admin.NewResource("plans", admin.NockRepo[Plan](Plans, PlanSlug), admin.Labels("Plan", "Plans"), admin.Icon("tag"),
		admin.InGroup("Partners"), admin.Kind("plan"), admin.DefaultSort("name", false), admin.RequireTxAudit()).
		Key(func(p *Plan) string { return p.Slug }).
		Title(func(p *Plan) string { return p.Name }).
		Fields(
			admin.Text("slug", admin.Get(func(p *Plan) string { return p.Slug })).Col(PlanSlug).Required().Pattern(`^[a-z][a-z0-9-]*$`).CreateOnly(),
			admin.Text("name", admin.Get(func(p *Plan) string { return p.Name })).Col(PlanName).Required().MaxLen(60).Sortable().Searchable(),
			admin.Number("rate_bp", admin.Get(func(p *Plan) int64 { return p.RateBP })).Col(PlanRate).Label("Partner rate (bp)").Min(0).Max(10000).AuditValues(),
			admin.Number("margin_bp", admin.Get(func(p *Plan) int64 { return p.MarginBP })).Col(PlanMargin).Label("Margin (bp)").Min(0).Max(10000).
				Can("plan:see-margin").AuditValues(),
		)
}

// PartnerResource is CRUD over partners. The upline is searchable for
// nobody: it is Sensitive, so the index search and the palette skip it.
func PartnerResource(plans *admin.Resource[Plan, string], lines *admin.Resource[PayoutLine, int64]) *admin.Resource[Partner, string] {
	return partnerResource(admin.NockRepo[Partner](Partners, PartnerID), plans, lines)
}

func partnerResource(repo admin.Repository[Partner, string], plans *admin.Resource[Plan, string], lines *admin.Resource[PayoutLine, int64]) *admin.Resource[Partner, string] {
	return admin.NewResource("partners", repo, admin.Labels("Partner", "Partners"), admin.Icon("handshake"),
		admin.InGroup("Partners"), admin.Kind("partner"), admin.DefaultSort("name", false), admin.RequireTxAudit(), admin.GlobalSearch(5)).
		Key(func(p *Partner) string { return p.ID }).
		Title(func(p *Partner) string { return p.Name }).
		Subtitle(func(p *Partner) string { return p.ID }).
		Fields(
			admin.Text("id", admin.Get(func(p *Partner) string { return p.ID })).Col(PartnerID).Label("ID").Required().Pattern(`^[a-z][a-z0-9-]*$`).CreateOnly(),
			admin.Text("name", admin.Get(func(p *Partner) string { return p.Name })).Col(PartnerName).Required().MaxLen(80).Sortable().Searchable(),
			admin.BelongsTo("plan", admin.Get(func(p *Partner) string { return p.Plan }), plans).Col(PartnerPlan).Required(),
			admin.Status("status", admin.Get(func(p *Partner) string { return p.Status }),
				admin.Opt("active", "Active").Tone(admin.Success), admin.Opt("paused", "Paused").Tone(admin.Warning)).Col(PartnerStatus).Required(),
			admin.Toggle("w9_on_file", admin.Get(func(p *Partner) bool { return p.W9OnFile })).Col(PartnerW9).Label("W-9 on file"),
			admin.Text("upline", admin.Get(func(p *Partner) string { return p.Upline })).Col(PartnerUpline).Can("partner:see-upline").Sensitive().Searchable().HideFromIndex(),
		).
		Relations(admin.HasManyVia[string]("payouts", lines).Label("Payouts"))
}

// PayoutLineResource lists run lines; it is reached from runs and partners.
func PayoutLineResource(opts ...admin.NockOption) *admin.Resource[PayoutLine, int64] {
	return admin.NewResource("payout_lines", payoutLineRepo{admin.NockRepo[PayoutLine](PayoutLines, PayoutLineID, opts...)},
		admin.Labels("Payout line", "Payout lines"), admin.Icon("wallet"), admin.InGroup("Partners"), admin.Kind("payout_line"), admin.Hidden()).
		Key(func(l *PayoutLine) int64 { return l.ID }).
		Title(func(l *PayoutLine) string { return fmt.Sprintf("%s · %s", l.RunID, l.PartnerID) })
}

func payoutLineFields(lines *admin.Resource[PayoutLine, int64], partners *admin.Resource[Partner, string]) {
	lines.Fields(
		admin.Text("run_id", admin.Get(func(l *PayoutLine) string { return l.RunID })).Col(PayoutLineRun).Label("Run").Sortable(),
		admin.BelongsTo("partner_id", admin.Get(func(l *PayoutLine) string { return l.PartnerID }), partners).Col(PayoutLineWho).Label("Partner"),
		admin.Money("amount_cents", admin.Get(func(l *PayoutLine) int64 { return l.AmountCents }), "USD").Col(PayoutLineAmt).Label("Amount").Sortable(),
		admin.Boolean("posted", admin.Get(func(l *PayoutLine) bool { return l.Posted })).Col(PayoutLinePost),
	)
}

// PayoutRunResource lists runs, read-only, with the approval action and
// each run's lines.
func PayoutRunResource(lines *admin.Resource[PayoutLine, int64]) *admin.Resource[PayoutRun, string] {
	return admin.NewResource("payout_runs", readOnly[PayoutRun, string]{admin.NockRepo[PayoutRun](PayoutRuns, RunID)},
		admin.Labels("Payout run", "Payout runs"), admin.Icon("wallet"), admin.InGroup("Partners"), admin.Kind("payout"),
		admin.DefaultSort("created_at", true), admin.RequireTxAudit()).
		Key(func(r *PayoutRun) string { return r.ID }).
		Title(func(r *PayoutRun) string { return "Run " + r.ID }).
		Subtitle(func(r *PayoutRun) string { return "Period " + r.Period }).
		Fields(
			admin.Text("period", admin.Get(func(r *PayoutRun) string { return r.Period })).Col(RunPeriod).Sortable().Searchable(),
			admin.Status("status", admin.Get(func(r *PayoutRun) string { return r.Status }), runStatus...).Col(RunStatus),
			admin.Money("total_cents", admin.Get(func(r *PayoutRun) int64 { return r.TotalCents }), "USD").Col(RunTotal).Label("Total").Sortable(),
			admin.Text("created_by", admin.Get(func(r *PayoutRun) string { return r.CreatedBy })).Col(RunCreatedBy).Label("Created by"),
			admin.Text("approved_by", admin.Get(func(r *PayoutRun) string { return r.ApprovedBy })).Col(RunApprovedBy).Label("Approved by"),
			admin.DateTime("created_at", admin.Get(func(r *PayoutRun) time.Time { return r.CreatedAt })).Col(RunCreatedAt).Label("Created").Sortable(),
		).
		Relations(admin.HasManyVia[string]("lines", lines).Label("Lines")).
		Actions(approveRun())
}

// voidOrder voids an unshipped order in the panel's transaction.
func voidOrder() admin.ActionDef[Order, string] {
	return admin.Action[Order, string, struct{}]("void", "Void").
		When(func(_ context.Context, o *Order) bool { return o.Status == "paid" && o.RefundedCents == 0 }).
		Confirm("Void this order?", "A voided order is never charged or shipped.").Destructive().Transactional().
		Run(func(ctx context.Context, rows []*Order, _ struct{}, _ admin.RunInfo) (admin.Result, error) {
			res, err := nock.Exec(ctx, admin.Exec(ctx), nock.Update(Orders).Set(OrderStatus.Set("voided")).
				Where(OrderID.Eq(rows[0].ID), OrderStatus.Eq("paid"), OrderRefunded.Eq(0)))
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return nil, errors.New("the order changed; reload and try again")
			}
			return admin.Toastf("Voided #%s", rows[0].Number), nil
		})
}

// Setting reads one setting.
func Setting(ctx context.Context, ex nock.Executor, key string) (string, error) {
	v, err := nock.Scalar[string](ctx, ex, nock.Select(SettingValue).From(Settings).Where(SettingKey.Eq(key)))
	if errors.Is(err, nock.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}
