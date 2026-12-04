package shop

import (
	"context"
	"database/sql"
	"html"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/nock"
)

// Roles of the back office.
var Roles = []rbac.Role{
	{Name: "owner", Permissions: []rbac.Permission{"*"}},
	{Name: "manager", Permissions: []rbac.Permission{
		"admin:access",
		"product:list", "product:view", "product:create", "product:update", "product:delete", "product:archive",
		"category:list", "category:view", "category:create", "category:update",
		"order:list", "order:view",
	}},
	{Name: "clerk", Permissions: []rbac.Permission{"admin:access", "product:list", "product:view", "order:list", "order:view"}},
	{Name: "customer", Permissions: []rbac.Permission{"product:list"}},
}

// Policy is the rbac policy of the panel: archived products are frozen for
// everyone but owners.
func Policy() (*rbac.Policy, error) {
	pol, err := rbac.NewPolicy(Roles...)
	if err != nil {
		return nil, err
	}
	pol.RegisterResource("product", func(_ context.Context, s rbac.Subject, perm rbac.Permission, res any) error {
		p, ok := res.(*Product)
		if ok && p.Status == "archived" && perm != "product:view" && perm != "product:list" && !slices.Contains(s.Roles, "owner") {
			return rbac.ErrForbidden
		}
		return nil
	})
	return pol, nil
}

// archive is a row action that needs product:archive and shows only for
// products that are not archived yet.
func archive() admin.ActionDef[Product, int64] {
	return admin.Action[Product, int64, struct{}]("archive", "Archive").
		When(func(_ context.Context, p *Product) bool { return p.Status != "archived" }).
		Confirm("Archive this product?").Destructive().Transactional().
		Run(func(ctx context.Context, rows []*Product, _ struct{}, _ admin.RunInfo) (admin.Result, error) {
			for _, p := range rows {
				if _, err := nock.Exec(ctx, admin.Exec(ctx), nock.Update(Products).
					Set(ProductStatus.Set("archived"), ProductActive.Set(false)).Where(ProductID.Eq(p.ID))); err != nil {
					return nil, err
				}
			}
			return admin.Toastf("Archived %s", rows[0].Name), nil
		})
}

// Markdown renders product descriptions as escaped paragraphs. A real app
// passes its own sanitizing Markdown renderer.
func Markdown(_ context.Context, src string) (crest.Component, error) {
	var b strings.Builder
	for _, para := range strings.Split(strings.TrimSpace(src), "\n\n") {
		if para = strings.TrimSpace(para); para != "" {
			b.WriteString("<p>" + html.EscapeString(para) + "</p>")
		}
	}
	return crest.RawString(b.String()), nil
}

// NewPanel defines the back office at /admin. db serves the orders
// repository; the Nock database comes from WithDB or fletch.MountAdmin.
func NewPanel(db *sql.DB, d nock.Dialect, opts ...admin.PanelOption) (*admin.Panel, error) {
	pol, err := Policy()
	if err != nil {
		return nil, err
	}
	base := []admin.PanelOption{
		admin.WithBrand(admin.Brand{Name: "Meridian Supply"}),
		admin.WithPolicy(pol),
		admin.WithTxAudit(admin.SQLAudit),
		admin.WithMarkdown(Markdown),
		admin.WithNav(admin.Group("Catalog", "package"), admin.Group("Commerce", "shopping-cart")),
	}
	p := admin.New("admin", append(base, opts...)...)
	if err := p.Register(
		ProductResource().Actions(archive()),
		CategoryResource(),
		OrderResource(OrderRepo{DB: db, Dialect: d}),
	); err != nil {
		return nil, err
	}
	return p, nil
}
