package shop

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
)

var (
	Categories   = nock.T("categories")
	CategorySlug = nock.NewCol[string]("categories", "slug")
	CategoryName = nock.NewCol[string]("categories", "name")

	Products          = nock.T("products")
	ProductID         = nock.NewCol[int64]("products", "id")
	ProductName       = nock.NewCol[string]("products", "name")
	ProductSKU        = nock.NewCol[string]("products", "sku")
	ProductStatus     = nock.NewCol[string]("products", "status")
	ProductCategory   = nock.NewCol[string]("products", "category")
	ProductVendor     = nock.NewCol[string]("products", "vendor")
	ProductDesc       = nock.NewCol[string]("products", "description")
	ProductNotes      = nock.NewCol[string]("products", "notes")
	ProductSpecs      = nock.NewCol[[]byte]("products", "specs")
	ProductPrice      = nock.NewCol[int64]("products", "price_cents")
	ProductCost       = nock.NewCol[int64]("products", "cost_cents")
	ProductStock      = nock.NewCol[int64]("products", "stock")
	ProductImage      = nock.NewCol[string]("products", "image")
	ProductDatasheet  = nock.NewCol[string]("products", "datasheet")
	ProductActive     = nock.NewCol[bool]("products", "active")
	ProductTags       = nock.NewCol[[]byte]("products", "tags")
	ProductAttributes = nock.NewCol[[]byte]("products", "attributes")
	ProductLaunchOn   = nock.NewCol[time.Time]("products", "launch_on")
	ProductUpdatedAt  = nock.NewCol[time.Time]("products", "updated_at")

	ProductCategories = nock.T("product_categories")
	PCProduct         = nock.NewCol[int64]("product_categories", "product_id")
	PCCategory        = nock.NewCol[string]("product_categories", "category")
)

// Category is a row of categories.
type Category struct {
	Slug string `db:"slug"`
	Name string `db:"name"`
}

// Product is a row of products.
type Product struct {
	ID          int64      `db:"id"`
	Name        string     `db:"name"`
	SKU         string     `db:"sku"`
	Status      string     `db:"status"`
	Category    string     `db:"category"`
	Vendor      string     `db:"vendor"`
	Description string     `db:"description"`
	Notes       string     `db:"notes"`
	Specs       []byte     `db:"specs"`
	PriceCents  int64      `db:"price_cents"`
	CostCents   int64      `db:"cost_cents"`
	Stock       int64      `db:"stock"`
	Image       string     `db:"image"`
	Datasheet   string     `db:"datasheet"`
	Active      bool       `db:"active"`
	Tags        []byte     `db:"tags"`
	Attributes  []byte     `db:"attributes"`
	LaunchOn    *time.Time `db:"launch_on"`
	UpdatedAt   time.Time  `db:"updated_at"`
}

func (p *Product) tagList() []string {
	var out []string
	_ = json.Unmarshal(p.Tags, &out)
	return out
}

var productStatus = []admin.Option{
	admin.Opt("draft", "Draft").Tone(admin.Neutral),
	admin.Opt("active", "Active").Tone(admin.Success),
	admin.Opt("archived", "Archived").Tone(admin.Warning),
}

// vendorScope limits a subject with a vendor attribute to that vendor's
// products, on every read and write.
func vendorScope(ctx context.Context) (nock.Expr, error) {
	s, _ := rbac.SubjectFrom(ctx)
	if v, ok := s.Attrs["vendor"].(string); ok {
		return ProductVendor.Eq(v), nil
	}
	return nil, nil
}

// ProductResource is full CRUD over the products table, scoped by vendor,
// with optimistic locking on updated_at. Its category is picked from cats,
// its CoA lots are managed from lots, and its extra categories are linked
// through product_categories.
func ProductResource(cats *admin.Resource[Category, string], lots *admin.Resource[CoALot, int64]) *admin.Resource[Product, int64] {
	repo := admin.NockRepo[Product](Products, ProductID, admin.Scope(vendorScope), admin.Version(ProductUpdatedAt))
	return admin.NewResource("products", repo, admin.Labels("Product", "Products"), admin.Icon("package"),
		admin.InGroup("Catalog"), admin.Kind("product"), admin.DefaultSort("name", false), admin.RequireTxAudit()).
		Key(func(p *Product) int64 { return p.ID }).
		Title(func(p *Product) string { return p.Name }).
		Subtitle(func(p *Product) string { return p.SKU }).
		Fields(
			admin.Text("name", admin.Get(func(p *Product) string { return p.Name })).Col(ProductName).Required().MaxLen(80).Sortable().Searchable(),
			admin.Text("sku", admin.Get(func(p *Product) string { return p.SKU })).Col(ProductSKU).Label("SKU").Required().Pattern(`^[A-Z0-9-]+$`).Sortable().Searchable(),
			admin.Status("status", admin.Get(func(p *Product) string { return p.Status }), productStatus...).Col(ProductStatus).Required().Editable(),
			admin.BelongsTo("category", admin.Get(func(p *Product) string { return p.Category }), cats).Col(ProductCategory).Required(),
			admin.Text("vendor", admin.Get(func(p *Product) string { return p.Vendor })).Col(ProductVendor).Can("product:see-vendor").ExceptOnForms().Sortable(),
			admin.Image("image", admin.Get(func(p *Product) string { return p.Image }), admin.Upload{Prefix: "products", MaxBytes: 2 << 20}).Col(ProductImage),
			admin.Money("price_cents", admin.Get(func(p *Product) int64 { return p.PriceCents }), "USD").Col(ProductPrice).Label("Price").Min(0).Sortable().AuditValues(),
			admin.Money("cost_cents", admin.Get(func(p *Product) int64 { return p.CostCents }), "USD").Col(ProductCost).Label("Cost").Min(0).
				Can("product:see-cost").Sensitive().HideFromIndex(),
			admin.Number("stock", admin.Get(func(p *Product) int64 { return p.Stock })).Col(ProductStock).Min(0).Sortable(),
			admin.Toggle("active", admin.Get(func(p *Product) bool { return p.Active })).Col(ProductActive),
			admin.Date("launch_on", admin.GetNull(func(p *Product) *time.Time { return p.LaunchOn })).Col(ProductLaunchOn).Nullable().
				DependsOn("active").
				VisibleWhen(func(_ context.Context, vals admin.Values) bool {
					on, _ := admin.ValueOf[bool](vals, "active")
					return on
				}).HideFromIndex(),
			admin.Tags("tags", admin.Get(func(p *Product) []string { return p.tagList() })).ColJSON(ProductTags).HideFromIndex(),
			admin.KeyValue("attributes", admin.GetNull(func(p *Product) *[]byte {
				if p.Attributes == nil {
					return nil
				}
				return &p.Attributes
			})).Col(ProductAttributes).Nullable().HideFromIndex(),
			admin.Markdown("description", admin.Get(func(p *Product) string { return p.Description })).Col(ProductDesc).HideFromIndex(),
			admin.Textarea("notes", admin.Get(func(p *Product) string { return p.Notes })).Col(ProductNotes).Label("Internal notes").HideFromIndex(),
			admin.JSON("specs", admin.GetNull(func(p *Product) *[]byte {
				if p.Specs == nil {
					return nil
				}
				return &p.Specs
			})).Col(ProductSpecs).Label("Specifications").Nullable().HideFromIndex(),
			admin.File("datasheet", admin.Get(func(p *Product) string { return p.Datasheet }),
				admin.Upload{Prefix: "datasheets", MaxBytes: 5 << 20, Accept: []string{"application/pdf"}}).Col(ProductDatasheet).HideFromIndex(),
			admin.DateTime("updated_at", admin.Get(func(p *Product) time.Time { return p.UpdatedAt })).ExceptOnForms().Sortable(),
		).
		Filters(
			admin.FilterIn(ProductStatus, "Status", productStatus...),
			admin.FilterBelongsTo(ProductCategory, "Category", cats),
			admin.FilterBool(ProductActive, "Active"),
			admin.FilterNumberRange(ProductStock, "Stock"),
			admin.FilterDateRangeOn(ProductUpdatedAt, "Updated"),
		).
		Lenses(
			admin.Lens("low-stock", "Low stock", admin.Where(ProductStock.Lt(10)), admin.SortBy("stock")),
			admin.Lens("drafts", "Drafts", admin.FilterPreset("status", "draft")),
		).
		Relations(
			admin.HasMany("coa_lots", lots, LotProduct).Label("CoA lots").Inline(),
			admin.BelongsToMany("categories", cats, admin.Pivot[int64, string]{Table: ProductCategories, Parent: PCProduct, Related: PCCategory}).Label("Categories"),
		)
}

// StockInput is the dialog of the stock adjustment action.
type StockInput struct {
	Delta  int64
	Reason string
}

// adjustStock changes the stock of one product or of a selection by the same
// amount in one transaction. The stock CHECK constraint is the guard: a
// change that takes any row below zero rolls the whole run back.
func adjustStock() admin.ActionDef[Product, int64] {
	return admin.Action[Product, int64, StockInput]("adjust-stock", "Adjust stock").Both().
		Form(
			admin.InNumber("delta", func(in *StockInput) *int64 { return &in.Delta }).Label("Change by").Required().
				Help("Negative numbers take stock out.").AuditValue(),
			admin.InText("reason", func(in *StockInput) *string { return &in.Reason }).Required().MaxLen(120).AuditValue(),
		).
		Validate(func(_ context.Context, _ []*Product, in *StockInput) error {
			if in.Delta == 0 {
				return admin.FieldError("delta", "must not be zero")
			}
			return nil
		}).
		Transactional().
		Run(func(ctx context.Context, rows []*Product, in StockInput, _ admin.RunInfo) (admin.Result, error) {
			now := time.Now().UTC()
			for _, p := range rows {
				_, err := nock.Exec(ctx, admin.Exec(ctx), nock.Update(Products).
					Set(ProductStock.SetExpr(nock.Raw("stock + ?", in.Delta)), ProductUpdatedAt.Set(now)).Where(ProductID.Eq(p.ID)))
				if isCheckViolation(err) {
					return nil, admin.FieldError("delta", "would take the stock of "+p.Name+" below zero")
				}
				if err != nil {
					return nil, err
				}
			}
			if len(rows) == 1 {
				return admin.Toastf("Adjusted the stock of %s", rows[0].Name), nil
			}
			return admin.Toastf("Adjusted the stock of %d products", len(rows)), nil
		})
}

func isCheckViolation(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "check constraint")
}

// CategoryResource is full CRUD over categories, keyed by slug.
func CategoryResource() *admin.Resource[Category, string] {
	repo := admin.NockRepo[Category](Categories, CategorySlug)
	return admin.NewResource("categories", repo, admin.Labels("Category", "Categories"), admin.Icon("tag"),
		admin.InGroup("Catalog"), admin.Kind("category"), admin.DefaultSort("name", false)).
		Key(func(c *Category) string { return c.Slug }).
		Title(func(c *Category) string { return c.Name }).
		Fields(
			admin.Text("slug", admin.Get(func(c *Category) string { return c.Slug })).Col(CategorySlug).Required().CreateOnly().Pattern(`^[a-z0-9-]+$`).Sortable(),
			admin.Text("name", admin.Get(func(c *Category) string { return c.Name })).Col(CategoryName).Required().Sortable().Searchable(),
		)
}
