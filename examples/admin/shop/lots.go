package shop

import (
	"context"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/nock"
)

var (
	CoALots        = nock.T("coa_lots")
	LotID          = nock.NewCol[int64]("coa_lots", "id")
	LotProduct     = nock.NewCol[int64]("coa_lots", "product_id")
	LotCode        = nock.NewCol[string]("coa_lots", "lot")
	LotLab         = nock.NewCol[string]("coa_lots", "lab")
	LotStatus      = nock.NewCol[string]("coa_lots", "status")
	LotPublishedAt = nock.NewCol[time.Time]("coa_lots", "published_at")
)

// CoALot is a certificate-of-analysis lot of a product.
type CoALot struct {
	ID          int64      `db:"id"`
	ProductID   int64      `db:"product_id"`
	Lot         string     `db:"lot"`
	Lab         string     `db:"lab"`
	Status      string     `db:"status"`
	PublishedAt *time.Time `db:"published_at"`
}

var lotStatus = []admin.Option{
	admin.Opt("draft", "Draft").Tone(admin.Neutral),
	admin.Opt("published", "Published").Tone(admin.Success),
}

// publishLot is a row action that publishes a draft certificate.
func publishLot() admin.ActionDef[CoALot, int64] {
	return admin.Action[CoALot, int64, struct{}]("publish", "Publish").
		When(func(_ context.Context, l *CoALot) bool { return l.Status != "published" }).
		Confirm("Publish this certificate?", "Buyers can download it once it is published.").Transactional().
		Run(func(ctx context.Context, rows []*CoALot, _ struct{}, _ admin.RunInfo) (admin.Result, error) {
			now := time.Now().UTC()
			for _, l := range rows {
				if _, err := nock.Exec(ctx, admin.Exec(ctx), nock.Update(CoALots).
					Set(LotStatus.Set("published"), LotPublishedAt.Set(now)).Where(LotID.Eq(l.ID))); err != nil {
					return nil, err
				}
			}
			return admin.Toastf("Published lot %s", rows[0].Lot), nil
		})
}

// LotResource is CRUD over certificate-of-analysis lots, managed from the
// product's detail view. products is the BelongsTo target of a lot.
func LotResource() *admin.Resource[CoALot, int64] {
	repo := admin.NockRepo[CoALot](CoALots, LotID)
	return admin.NewResource("coa_lots", repo, admin.Labels("CoA lot", "CoA lots"), admin.Icon("bookmark"),
		admin.InGroup("Catalog"), admin.Kind("coa_lot"), admin.DefaultSort("lot", false), admin.Hidden(), admin.RequireTxAudit()).
		Key(func(l *CoALot) int64 { return l.ID }).
		Title(func(l *CoALot) string { return l.Lot }).
		Subtitle(func(l *CoALot) string { return l.Lab }).
		Actions(publishLot())
}

// lotFields adds the fields that point at products, which are defined after
// lots so the two resources can reference each other.
func lotFields(lots *admin.Resource[CoALot, int64], products *admin.Resource[Product, int64]) {
	lots.Fields(
		admin.Text("lot", admin.Get(func(l *CoALot) string { return l.Lot })).Col(LotCode).Label("Lot").Required().MaxLen(40).Sortable().Searchable(),
		admin.BelongsTo("product_id", admin.Get(func(l *CoALot) int64 { return l.ProductID }), products).Col(LotProduct).Label("Product").Required(),
		admin.Text("lab", admin.Get(func(l *CoALot) string { return l.Lab })).Col(LotLab).MaxLen(80),
		admin.Status("status", admin.Get(func(l *CoALot) string { return l.Status }), lotStatus...).Col(LotStatus).ExceptOnForms(),
		admin.DateTime("published_at", admin.GetNull(func(l *CoALot) *time.Time { return l.PublishedAt })).Col(LotPublishedAt).Label("Published").Nullable().ExceptOnForms(),
	)
}
