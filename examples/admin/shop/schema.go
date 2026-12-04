// Package shop is a small store back office built with fletch/admin: a
// Nock-backed products resource, a categories resource, and orders over a
// hand-written SQL repository.
package shop

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
)

// Schema returns the DDL for d. The audit table has the columns of
// audit/postgres.SchemaSQL, which admin.SQLAudit writes.
func Schema(d nock.Dialect) string {
	if d == nock.Postgres {
		return `
CREATE TABLE categories (slug text PRIMARY KEY, name text NOT NULL);
CREATE TABLE products (
  id bigserial PRIMARY KEY,
  name text NOT NULL,
  sku text NOT NULL UNIQUE,
  status text NOT NULL DEFAULT 'draft',
  category text NOT NULL REFERENCES categories(slug),
  vendor text NOT NULL DEFAULT '',
  description text NOT NULL DEFAULT '',
  notes text NOT NULL DEFAULT '',
  specs jsonb,
  price_cents bigint NOT NULL DEFAULT 0,
  cost_cents bigint NOT NULL DEFAULT 0,
  stock bigint NOT NULL DEFAULT 0 CHECK (stock >= 0),
  image text NOT NULL DEFAULT '',
  datasheet text NOT NULL DEFAULT '',
  active boolean NOT NULL DEFAULT false,
  tags jsonb NOT NULL DEFAULT '[]',
  attributes jsonb,
  launch_on timestamptz,
  updated_at timestamptz NOT NULL
);
CREATE TABLE orders (
  id text PRIMARY KEY,
  number text NOT NULL,
  status text NOT NULL,
  buyer text NOT NULL,
  partner text NOT NULL,
  product_id bigint NOT NULL REFERENCES products(id),
  total_cents bigint NOT NULL,
  margin_cents bigint NOT NULL,
  refunded_cents bigint NOT NULL DEFAULT 0 CHECK (refunded_cents >= 0 AND refunded_cents <= total_cents),
  placed_at timestamptz NOT NULL
);
CREATE TABLE order_lines (
  id bigserial PRIMARY KEY,
  order_id text NOT NULL REFERENCES orders(id),
  product_id bigint NOT NULL REFERENCES products(id),
  qty bigint NOT NULL CHECK (qty > 0),
  unit_cents bigint NOT NULL
);
CREATE TABLE refunds (
  id bigserial PRIMARY KEY,
  order_id text NOT NULL REFERENCES orders(id),
  run_id text NOT NULL UNIQUE,
  amount_cents bigint NOT NULL CHECK (amount_cents > 0),
  reason text NOT NULL DEFAULT '',
  state text NOT NULL DEFAULT 'pending',
  gateway_ref text NOT NULL DEFAULT ''
);
CREATE TABLE product_categories (
  product_id bigint NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  category text NOT NULL REFERENCES categories(slug) ON DELETE CASCADE,
  PRIMARY KEY (product_id, category)
);
CREATE TABLE coa_lots (
  id bigserial PRIMARY KEY,
  product_id bigint NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  lot text NOT NULL,
  lab text NOT NULL DEFAULT '',
  status text NOT NULL DEFAULT 'draft',
  published_at timestamptz
);
CREATE TABLE fletch_audit_log (
  id bigserial PRIMARY KEY,
  occurred_at timestamptz NOT NULL,
  actor text NOT NULL DEFAULT '',
  action text NOT NULL,
  resource text NOT NULL DEFAULT '',
  outcome text NOT NULL CHECK (outcome IN ('success', 'failure', 'denied')),
  request_id text NOT NULL DEFAULT '',
  ip text NOT NULL DEFAULT '',
  metadata jsonb NOT NULL DEFAULT '{}'::jsonb
);`
	}
	return `
CREATE TABLE categories (slug TEXT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE products (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  sku TEXT NOT NULL UNIQUE,
  status TEXT NOT NULL DEFAULT 'draft',
  category TEXT NOT NULL REFERENCES categories(slug),
  vendor TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  specs TEXT,
  price_cents INTEGER NOT NULL DEFAULT 0,
  cost_cents INTEGER NOT NULL DEFAULT 0,
  stock INTEGER NOT NULL DEFAULT 0 CHECK (stock >= 0),
  image TEXT NOT NULL DEFAULT '',
  datasheet TEXT NOT NULL DEFAULT '',
  active BOOLEAN NOT NULL DEFAULT false,
  tags TEXT NOT NULL DEFAULT '[]',
  attributes TEXT,
  launch_on TIMESTAMP,
  updated_at TIMESTAMP NOT NULL
);
CREATE TABLE orders (
  id TEXT PRIMARY KEY,
  number TEXT NOT NULL,
  status TEXT NOT NULL,
  buyer TEXT NOT NULL,
  partner TEXT NOT NULL,
  product_id INTEGER NOT NULL REFERENCES products(id),
  total_cents INTEGER NOT NULL,
  margin_cents INTEGER NOT NULL,
  refunded_cents INTEGER NOT NULL DEFAULT 0 CHECK (refunded_cents >= 0 AND refunded_cents <= total_cents),
  placed_at TIMESTAMP NOT NULL
);
CREATE TABLE order_lines (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  order_id TEXT NOT NULL REFERENCES orders(id),
  product_id INTEGER NOT NULL REFERENCES products(id),
  qty INTEGER NOT NULL CHECK (qty > 0),
  unit_cents INTEGER NOT NULL
);
CREATE TABLE refunds (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  order_id TEXT NOT NULL REFERENCES orders(id),
  run_id TEXT NOT NULL UNIQUE,
  amount_cents INTEGER NOT NULL CHECK (amount_cents > 0),
  reason TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT 'pending',
  gateway_ref TEXT NOT NULL DEFAULT ''
);
CREATE TABLE product_categories (
  product_id INTEGER NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  category TEXT NOT NULL REFERENCES categories(slug) ON DELETE CASCADE,
  PRIMARY KEY (product_id, category)
);
CREATE TABLE coa_lots (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  product_id INTEGER NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  lot TEXT NOT NULL,
  lab TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'draft',
  published_at TIMESTAMP
);
CREATE TABLE fletch_audit_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  occurred_at TIMESTAMP NOT NULL,
  actor TEXT NOT NULL DEFAULT '',
  action TEXT NOT NULL,
  resource TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL CHECK (outcome IN ('success', 'failure', 'denied')),
  request_id TEXT NOT NULL DEFAULT '',
  ip TEXT NOT NULL DEFAULT '',
  metadata TEXT NOT NULL DEFAULT '{}'
);`
}

// Migrate creates the shop tables and the admin.Tables of the panel's
// StateStore on db.
func Migrate(ctx context.Context, db *sql.DB, d nock.Dialect) error {
	state, err := AdminTablesDDL(d)
	if err != nil {
		return err
	}
	for _, stmt := range strings.Split(Schema(d)+";"+bioTideSchema(d)+";"+state, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("shop: migrate: %w", err)
		}
	}
	return nil
}

// AdminTablesDDL is the DDL of admin.Tables for d, as an app's generated
// migration would hold it.
func AdminTablesDDL(d nock.Dialect) (string, error) {
	var next diff.Schema
	for _, td := range admin.Tables {
		next.Tables = append(next.Tables, td.Spec())
	}
	dd := diff.SQLite
	if d == nock.Postgres {
		dd = diff.Postgres
	}
	res, err := diff.Generate(&diff.Schema{}, &next, diff.Options{Dialect: dd})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, ln := range strings.Split(res.Up, "\n") {
		if s := strings.TrimSpace(ln); s != "" && !strings.HasPrefix(s, "--") {
			b.WriteString(ln + "\n")
		}
	}
	return b.String(), nil
}

// Seed inserts three categories, four products with their category links
// and certificate-of-analysis lots, and 23 orders, each with one line, split
// between the north and south partners, then the BioTide partners, plans,
// a paid November payout run, and settings.
func Seed(ctx context.Context, db nock.DB) error {
	for _, c := range [][2]string{{"fasteners", "Fasteners"}, {"tools", "Tools"}, {"supplies", "Supplies"}} {
		if _, err := nock.Exec(ctx, db, nock.Insert(Categories).Values(CategorySlug.Set(c[0]), CategoryName.Set(c[1]))); err != nil {
			return err
		}
	}
	updated := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, p := range []Product{
		{Name: "Anchor bolt", SKU: "ANC-1", Status: "active", Category: "fasteners", Vendor: "north", PriceCents: 1250, CostCents: 412, Stock: 120, Active: true, Tags: []byte(`["steel"]`)},
		{Name: "Hex nut", SKU: "HEX-6", Status: "active", Category: "fasteners", Vendor: "north", PriceCents: 35, CostCents: 9, Stock: 9000, Active: true, Tags: []byte(`[]`)},
		{Name: "Torque wrench", SKU: "TQW-1", Status: "draft", Category: "tools", Vendor: "south", PriceCents: 18900, CostCents: 7311, Stock: 4, Tags: []byte(`["calibrated"]`)},
		{Name: "Thread sealant", SKU: "SEAL-50", Status: "archived", Category: "supplies", Vendor: "south", PriceCents: 799, CostCents: 201, Tags: []byte(`[]`)},
	} {
		if _, err := nock.Exec(ctx, db, nock.Insert(Products).Values(
			ProductName.Set(p.Name), ProductSKU.Set(p.SKU), ProductStatus.Set(p.Status), ProductCategory.Set(p.Category),
			ProductVendor.Set(p.Vendor), ProductPrice.Set(p.PriceCents), ProductCost.Set(p.CostCents), ProductStock.Set(p.Stock),
			ProductActive.Set(p.Active), ProductTags.Set(p.Tags), ProductUpdatedAt.Set(updated),
		)); err != nil {
			return err
		}
	}
	placed := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	for i := range 23 {
		partner := "north"
		if i%2 == 1 {
			partner = "south"
		}
		if _, err := nock.Exec(ctx, db, nock.Insert(Orders).Values(
			OrderID.Set(fmt.Sprintf("ord_%d", 100+i)),
			OrderNumber.Set(fmt.Sprint(10400+i)),
			OrderStatus.Set([]string{"paid", "shipped", "refunded"}[i%3]),
			OrderBuyer.Set(fmt.Sprintf("buyer%d@example.com", i)),
			OrderPartner.Set(partner),
			OrderProduct.Set(int64(1+i%4)),
			OrderTotal.Set(int64(1000+i*137)),
			OrderMargin.Set(987654321+int64(i)),
			OrderPlacedAt.Set(placed.Add(time.Duration(i)*time.Hour)),
		)); err != nil {
			return err
		}
		if _, err := nock.Exec(ctx, db, nock.Insert(OrderLines).Values(
			LineOrder.Set(fmt.Sprintf("ord_%d", 100+i)), LineProduct.Set(int64(1+i%4)), LineQty.Set(int64(1)), LineUnit.Set(int64(1000+i*137)),
		)); err != nil {
			return err
		}
	}
	for _, pc := range []struct {
		product  int64
		category string
	}{{1, "fasteners"}, {2, "fasteners"}, {3, "tools"}} {
		if _, err := nock.Exec(ctx, db, nock.Insert(ProductCategories).Values(PCProduct.Set(pc.product), PCCategory.Set(pc.category))); err != nil {
			return err
		}
	}
	for _, l := range []CoALot{
		{ProductID: 1, Lot: "ANC-2611", Lab: "Eurofins", Status: "published", PublishedAt: &updated},
		{ProductID: 1, Lot: "ANC-2612", Lab: "Eurofins", Status: "draft"},
		{ProductID: 3, Lot: "TQW-2610", Lab: "SGS", Status: "draft"},
	} {
		published := LotPublishedAt.SetNull()
		if l.PublishedAt != nil {
			published = LotPublishedAt.Set(*l.PublishedAt)
		}
		if _, err := nock.Exec(ctx, db, nock.Insert(CoALots).Values(LotProduct.Set(l.ProductID), LotCode.Set(l.Lot), LotLab.Set(l.Lab), LotStatus.Set(l.Status), published)); err != nil {
			return err
		}
	}
	return SeedBioTide(ctx, db)
}
