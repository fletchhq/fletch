package shop

import (
	"context"
	"encoding/json"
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
	ProductActive     = nock.NewCol[bool]("products", "active")
	ProductTags       = nock.NewCol[[]byte]("products", "tags")
	ProductAttributes = nock.NewCol[[]byte]("products", "attributes")
	ProductLaunchOn   = nock.NewCol[time.Time]("products", "launch_on")
	ProductUpdatedAt  = nock.NewCol[time.Time]("products", "updated_at")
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
	Active      bool       `db:"active"`
	Tags        []byte     `db:"tags"`
	Attributes  []byte     `db:"attributes"`
	LaunchOn    *time.Time `db:"launch_on"`
	UpdatedAt   time.Time  `db:"updated_at"`
}

func (p *Product) tagList() []string {
	var out []string
	json.Unmarshal(p.Tags, &out)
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

// categoryOptions lists the categories for the product form.
func categoryOptions(ctx context.Context, _ admin.Values) ([]admin.Option, error) {
	rows, err := nock.All[Category](ctx, admin.Exec(ctx), nock.Select().From(Categories).OrderBy(nock.Asc(CategoryName)))
	if err != nil {
		return nil, err
	}
	opts := make([]admin.Option, len(rows))
	for i, c := range rows {
		opts[i] = admin.Opt(c.Slug, c.Name)
	}
	return opts, nil
}

// ProductResource is full CRUD over the products table, scoped by vendor,
// with optimistic locking on updated_at.
func ProductResource() *admin.Resource[Product, int64] {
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
			admin.Select("category", admin.Get(func(p *Product) string { return p.Category })).Col(ProductCategory).Required().OptionsFunc(categoryOptions),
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
			admin.DateTime("updated_at", admin.Get(func(p *Product) time.Time { return p.UpdatedAt })).ExceptOnForms().Sortable(),
		)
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
