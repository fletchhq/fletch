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

	"github.com/fletchhq/fletch/nock"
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
  stock bigint NOT NULL DEFAULT 0,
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
  placed_at timestamptz NOT NULL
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
  stock INTEGER NOT NULL DEFAULT 0,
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
  placed_at TIMESTAMP NOT NULL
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

// Migrate creates the tables on db.
func Migrate(ctx context.Context, db *sql.DB, d nock.Dialect) error {
	for _, stmt := range strings.Split(Schema(d), ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("shop: migrate: %w", err)
		}
	}
	return nil
}

// Seed inserts three categories, four products, and 23 orders split between
// the north and south partners.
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
	}
	return nil
}
