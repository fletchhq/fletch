package diff_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/schema"
)

const agentsSrc = `package agents

import "github.com/fletchhq/fletch/nock/schema"

const agentsTable = "agents"

var Tables = []*schema.TableDef{
	schema.Table(agentsTable,
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Col("email").VarChar(320).NotNull().Unique(),
		schema.Col("name").Text().NotNull(),
		schema.Timestamps(),
	),
}
`

const listingsSrc = `package listings

import s "github.com/fletchhq/fletch/nock/schema"

func Tables() []*s.TableDef {
	return []*s.TableDef{
		s.Table("listings",
			s.Col("id").UUID().PrimaryKey().Default("gen_random_uuid()"),
			s.Col("agent_id").BigInt().NotNull().References("agents.id").OnDelete(s.Cascade),
			s.Col("title").Text().NotNull(),
			s.Col("price").Numeric(12, 2).Check("price >= 0"),
			s.Col("status").Text().NotNull().Default("'draft'"),
		).Index("agent_id").PartialIndex("listings_active_idx", "status = " + "'active'", "agent_id", "price"),
	}
}
`

func writeProject(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, src := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func parse(t *testing.T, files map[string]string) *diff.Schema {
	t.Helper()
	s, err := diff.ParseProject(writeProject(t, files))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParseProject(t *testing.T) {
	s := parse(t, map[string]string{
		"modules/agents/schema.go":   agentsSrc,
		"modules/listings/schema.go": listingsSrc,
		"modules/empty/schema.go":    "package empty\n",
	})
	if len(s.Tables) != 2 || s.Tables[0].Name != "agents" || s.Tables[1].Name != "listings" {
		t.Fatalf("tables = %+v", s.Tables)
	}
	if s.Tables[0].Module != "modules/agents" || s.Tables[1].Module != "modules/listings" {
		t.Fatalf("modules = %q %q", s.Tables[0].Module, s.Tables[1].Module)
	}
	if len(s.Modules) != 2 || s.Modules[1].Package != "listings" || !contains(s.Modules[1].Declared, "Tables") {
		t.Fatalf("module info = %+v", s.Modules)
	}
	l := s.Tables[1]
	want := schema.Table("listings",
		schema.Col("id").UUID().PrimaryKey().Default("gen_random_uuid()"),
		schema.Col("agent_id").BigInt().NotNull().References("agents.id").OnDelete(schema.Cascade),
		schema.Col("title").Text().NotNull(),
		schema.Col("price").Numeric(12, 2).Check("price >= 0"),
		schema.Col("status").Text().NotNull().Default("'draft'"),
	).Index("agent_id").PartialIndex("listings_active_idx", "status = 'active'", "agent_id", "price").Spec()
	want.Module = "modules/listings"
	if !reflect.DeepEqual(l, want) {
		t.Fatalf("parsed listings differs from the DSL run directly:\n got %+v\nwant %+v", l, want)
	}
	a := s.Tables[0]
	if len(a.Columns) != 5 || a.Columns[3].Name != "created_at" || len(a.Indexes) != 1 || a.Indexes[0].Name != "agents_email_key" || !a.Indexes[0].Unique {
		t.Fatalf("agents = %+v", a)
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func TestParseErrors(t *testing.T) {
	for name, c := range map[string]struct{ src, want string }{
		"non-const ident": {`package m
import "github.com/fletchhq/fletch/nock/schema"
var name = "x"
var T = schema.Table(name, schema.Col("id").Text())`, "not a constant"},
		"unknown method": {`package m
import "github.com/fletchhq/fletch/nock/schema"
var T = schema.Table("x", schema.Col("id").Txt())`, "has no method Txt"},
		"bad arg": {`package m
import "github.com/fletchhq/fletch/nock/schema"
var T = schema.Table("x", schema.Col("id").VarChar("a"))`, "argument 1 of VarChar"},
		"no type": {`package m
import "github.com/fletchhq/fletch/nock/schema"
var T = schema.Table("x", schema.Col("id"))`, "has no type"},
		"unknown fk": {`package m
import "github.com/fletchhq/fletch/nock/schema"
var T = schema.Table("x", schema.Col("y_id").Int().References("y.id"))`, "unknown table"},
	} {
		_, err := diff.ParseProject(writeProject(t, map[string]string{"modules/m/schema.go": c.src}))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	_, err := diff.ParseProject(writeProject(t, map[string]string{
		"modules/a/schema.go": `package a
import "github.com/fletchhq/fletch/nock/schema"
var T = schema.Table("dup", schema.Col("id").Text())`,
		"database/schema.go": `package database
import "github.com/fletchhq/fletch/nock/schema"
var T = schema.Table("dup", schema.Col("id").Text())`,
	}))
	if err == nil || !strings.Contains(err.Error(), "declared in both modules/a and database") {
		t.Fatalf("duplicate table: %v", err)
	}
}

func TestSortTablesAcrossModulesAndCycles(t *testing.T) {
	tables := []schema.TableSpec{
		schema.Table("photos", schema.Col("id").Int().PrimaryKey(), schema.Col("listing_id").UUID().References("listings.id")).Spec(),
		schema.Table("listings", schema.Col("id").UUID().PrimaryKey(), schema.Col("agent_id").Int().References("agents.id"), schema.Col("parent_id").UUID().References("listings.id")).Spec(),
		schema.Table("agents", schema.Col("id").Int().PrimaryKey()).Spec(),
	}
	got, err := diff.SortTables(tables)
	if err != nil {
		t.Fatal(err)
	}
	if names(got) != "agents,listings,photos" {
		t.Fatalf("order = %s", names(got))
	}
	cyc := []schema.TableSpec{
		schema.Table("a", schema.Col("b_id").Int().References("b.id")).Spec(),
		schema.Table("b", schema.Col("id").Int().PrimaryKey(), schema.Col("a_id").Int().References("a.b_id")).Spec(),
	}
	if _, err := diff.SortTables(cyc); !errors.Is(err, diff.ErrFKCycle) || !strings.Contains(err.Error(), "a, b") {
		t.Fatalf("cycle err = %v", err)
	}
}

func names(ts []schema.TableSpec) string {
	var out []string
	for _, t := range ts {
		out = append(out, t.Name)
	}
	return strings.Join(out, ",")
}

func TestGeneratePostgresCreate(t *testing.T) {
	s := parse(t, map[string]string{"modules/agents/schema.go": agentsSrc, "modules/listings/schema.go": listingsSrc})
	res, err := diff.Generate(nil, s, diff.Options{Dialect: diff.Postgres})
	if err != nil {
		t.Fatal(err)
	}
	wantUp := `CREATE TABLE "agents" (
  "id" BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
  "email" VARCHAR(320) NOT NULL,
  "name" TEXT NOT NULL,
  "created_at" TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
  "updated_at" TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX "agents_email_key" ON "agents" ("email");
CREATE TABLE "listings" (
  "id" UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  "agent_id" BIGINT NOT NULL CONSTRAINT "listings_agent_id_fkey" REFERENCES "agents" ("id") ON DELETE CASCADE,
  "title" TEXT NOT NULL,
  "price" NUMERIC(12, 2) CONSTRAINT "listings_price_check" CHECK (price >= 0),
  "status" TEXT NOT NULL DEFAULT 'draft'
);
CREATE INDEX "listings_agent_id_idx" ON "listings" ("agent_id");
CREATE INDEX "listings_active_idx" ON "listings" ("agent_id", "price") WHERE status = 'active';
`
	if res.Up != wantUp {
		t.Fatalf("up:\n%s\nwant:\n%s", res.Up, wantUp)
	}
	if res.Down != "DROP TABLE \"listings\";\nDROP TABLE \"agents\";\n" {
		t.Fatalf("down:\n%s", res.Down)
	}
	if res.NoTransaction || res.Destructive() || len(res.Changes) != 2 {
		t.Fatalf("result = %+v", res)
	}
	file := string(res.File())
	if !strings.HasPrefix(file, "-- +fletch up\nCREATE TABLE") || !strings.Contains(file, "\n-- +fletch down\nDROP TABLE") {
		t.Fatalf("file:\n%s", file)
	}
}

func TestGeneratePostgresAlter(t *testing.T) {
	prev := &diff.Schema{Tables: []schema.TableSpec{
		schema.Table("agents", schema.Col("id").BigInt().PrimaryKey(), schema.Col("nick").Text()).Spec(),
		schema.Table("listings",
			schema.Col("id").UUID().PrimaryKey(),
			schema.Col("agent_id").BigInt().References("agents.id"),
			schema.Col("title").Text().NotNull().Check("title <> ''"),
			schema.Col("legacy").Int(),
			schema.Col("price").Int(),
		).Index("title").Spec(),
		schema.Table("old_stuff", schema.Col("id").Int().PrimaryKey()).Spec(),
	}}
	next := &diff.Schema{Tables: []schema.TableSpec{
		schema.Table("agents", schema.Col("id").BigInt().PrimaryKey(), schema.Col("nick").Text()).Spec(),
		schema.Table("listings",
			schema.Col("id").UUID().PrimaryKey(),
			schema.Col("agent_id").BigInt().NotNull().References("agents.id").OnDelete(schema.Cascade),
			schema.Col("headline").Text().NotNull().Check("title <> ''"),
			schema.Col("price").BigInt().Default("0"),
			schema.Col("notes").Text(),
		).Index("headline").Spec(),
	}}
	res, err := diff.Generate(prev, next, diff.Options{Dialect: diff.Postgres, Renames: []diff.Rename{{Table: "listings", From: "title", To: "headline"}}})
	if err != nil {
		t.Fatal(err)
	}
	wantUp := `DROP INDEX "listings_title_idx";
ALTER TABLE "listings" RENAME COLUMN "title" TO "headline";
ALTER TABLE "listings" RENAME CONSTRAINT "listings_title_check" TO "listings_headline_check";
ALTER TABLE "listings" ADD COLUMN "notes" TEXT;
ALTER TABLE "listings" ALTER COLUMN "agent_id" SET NOT NULL;
ALTER TABLE "listings" DROP CONSTRAINT IF EXISTS "listings_agent_id_fkey";
ALTER TABLE "listings" ADD CONSTRAINT "listings_agent_id_fkey" FOREIGN KEY ("agent_id") REFERENCES "agents" ("id") ON DELETE CASCADE;
ALTER TABLE "listings" ALTER COLUMN "price" TYPE BIGINT USING "price"::BIGINT;
ALTER TABLE "listings" ALTER COLUMN "price" SET DEFAULT 0;
ALTER TABLE "listings" DROP COLUMN "legacy";
CREATE INDEX "listings_headline_idx" ON "listings" ("headline");
DROP TABLE "old_stuff";
`
	if res.Up != wantUp {
		t.Fatalf("up:\n%s\nwant:\n%s", res.Up, wantUp)
	}
	for _, want := range []string{
		`ALTER TABLE "listings" RENAME COLUMN "headline" TO "title";`,
		`CREATE TABLE "old_stuff" (`,
		`ALTER TABLE "listings" ADD COLUMN "legacy" INTEGER;`,
		`ALTER TABLE "listings" DROP COLUMN "notes";`,
		`ALTER TABLE "listings" ALTER COLUMN "agent_id" DROP NOT NULL;`,
	} {
		if !strings.Contains(res.Down, want) {
			t.Errorf("down lacks %q:\n%s", want, res.Down)
		}
	}
	if !res.Destructive() {
		t.Fatal("dropping a table and a column is not flagged destructive")
	}
	joined := strings.Join(res.Warnings, "\n")
	for _, w := range []string{"DROP TABLE old_stuff", "DROP COLUMN listings.legacy", "type of listings.price"} {
		if !strings.Contains(joined, w) {
			t.Errorf("warnings lack %q: %v", w, res.Warnings)
		}
	}
	if len(res.RenameCandidates) != 0 {
		t.Fatalf("a confirmed rename is still a candidate: %v", res.RenameCandidates)
	}
}

func TestRenameCandidates(t *testing.T) {
	prev := &diff.Schema{Tables: []schema.TableSpec{schema.Table("t", schema.Col("id").Int().PrimaryKey(), schema.Col("name").Text(), schema.Col("n").Int()).Spec()}}
	next := &diff.Schema{Tables: []schema.TableSpec{schema.Table("t", schema.Col("id").Int().PrimaryKey(), schema.Col("full_name").Text(), schema.Col("m").BigInt()).Spec()}}
	res, err := diff.Generate(prev, next, diff.Options{Dialect: diff.Postgres})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.RenameCandidates, []diff.Rename{{Table: "t", From: "name", To: "full_name"}}) {
		t.Fatalf("candidates = %v", res.RenameCandidates)
	}
	if !strings.Contains(res.Up, `DROP COLUMN "name"`) || !res.Destructive() {
		t.Fatalf("without a confirmed rename the column is dropped: %s", res.Up)
	}
	if _, err := diff.Generate(prev, next, diff.Options{Dialect: diff.Postgres, Renames: []diff.Rename{{Table: "t", From: "nope", To: "full_name"}}}); err == nil {
		t.Fatal("a rename of a missing column was accepted")
	}
	r, err := diff.ParseRename("t.name:full_name")
	if err != nil || r != (diff.Rename{Table: "t", From: "name", To: "full_name"}) || r.String() != "t.name:full_name" {
		t.Fatalf("ParseRename = %+v, %v", r, err)
	}
	for _, bad := range []string{"t.name", "name:x", ".a:b", "t.a:"} {
		if _, err := diff.ParseRename(bad); err == nil {
			t.Errorf("ParseRename(%q) accepted", bad)
		}
	}
}

func TestSQLiteRebuildAndSimpleAdd(t *testing.T) {
	prev := &diff.Schema{Tables: []schema.TableSpec{schema.Table("t", schema.Col("id").Int().PrimaryKey(), schema.Col("a").Text()).Spec()}}
	simple := &diff.Schema{Tables: []schema.TableSpec{schema.Table("t", schema.Col("id").Int().PrimaryKey(), schema.Col("a").Text(), schema.Col("b").Int().NotNull().Default("0")).Spec()}}
	res, err := diff.Generate(prev, simple, diff.Options{Dialect: diff.SQLite})
	if err != nil {
		t.Fatal(err)
	}
	if res.Up != "BEGIN;\nALTER TABLE \"t\" ADD COLUMN \"b\" INTEGER NOT NULL DEFAULT 0;\nCOMMIT;\n" {
		t.Fatalf("simple add: notx=%v up=%s", res.NoTransaction, res.Up)
	}
	if !strings.Contains(res.Down, "__nock_new_t") || !strings.HasPrefix(res.Down, "PRAGMA foreign_keys = OFF;\nBEGIN;\n") {
		t.Fatalf("dropping a column on SQLite should rebuild:\n%s", res.Down)
	}
	if !strings.HasPrefix(string(res.File()), "-- +fletch no-transaction\n") {
		t.Fatal("a rebuilding migration is not marked no-transaction")
	}
	stamp := &diff.Schema{Tables: []schema.TableSpec{schema.Table("t", schema.Col("id").Int().PrimaryKey(), schema.Col("a").Text(), schema.Timestamps()).Spec()}}
	res, err = diff.Generate(prev, stamp, diff.Options{Dialect: diff.SQLite})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Up, `INSERT INTO "__nock_new_t" ("id", "a") SELECT "id", "a" FROM "t";`) {
		t.Fatalf("CURRENT_TIMESTAMP default needs a rebuild on SQLite:\n%s", res.Up)
	}
}

// The migrator restores indexes a rebuild drops as a side effect, so an
// index removed from the schema must be dropped by name.
func TestSQLiteRebuildDropsRemovedIndexByName(t *testing.T) {
	prev := &diff.Schema{Tables: []schema.TableSpec{schema.Table("t", schema.Col("id").Int().PrimaryKey(), schema.Col("a").Text()).PartialIndex("t_a_idx", "a IS NOT NULL", "a").Spec()}}
	next := &diff.Schema{Tables: []schema.TableSpec{schema.Table("t", schema.Col("id").Int().PrimaryKey(), schema.Col("a").Text().NotNull()).Spec()}}
	res, err := diff.Generate(prev, next, diff.Options{Dialect: diff.SQLite})
	if err != nil {
		t.Fatal(err)
	}
	drop, rebuild := strings.Index(res.Up, `DROP INDEX IF EXISTS "t_a_idx";`), strings.Index(res.Up, "__nock_new_t")
	if drop < 0 || rebuild < 0 || drop > rebuild {
		t.Fatalf("rebuild should drop t_a_idx by name first:\n%s", res.Up)
	}
	if strings.Contains(res.Down, "DROP INDEX") || !strings.Contains(res.Down, `INDEX "t_a_idx"`) {
		t.Fatalf("down should recreate t_a_idx:\n%s", res.Down)
	}
}

func TestSnapshotRoundTripAndWriteMigration(t *testing.T) {
	s := parse(t, map[string]string{"modules/agents/schema.go": agentsSrc, "modules/listings/schema.go": listingsSrc})
	b, err := diff.MarshalSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	back, err := diff.UnmarshalSnapshot(b)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := diff.MarshalSnapshot(back)
	if string(b) != string(b2) {
		t.Fatal("snapshot is not stable across a round trip")
	}
	if res, _ := diff.Generate(back, s, diff.Options{Dialect: diff.SQLite}); !res.Empty() {
		t.Fatalf("a schema differs from its own snapshot: %+v", res.Changes)
	}

	dir := filepath.Join(t.TempDir(), "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manual := filepath.Join(dir, "20991231000000_manual.sql")
	if err := os.WriteFile(manual, []byte("-- +fletch up\nSELECT 1;\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	res, err := diff.Generate(nil, s, diff.Options{Dialect: diff.SQLite})
	if err != nil {
		t.Fatal(err)
	}
	path, err := diff.WriteMigration(dir, "Create Agents & Listings", time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), res, s)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != "20991231000001_create_agents_listings.sql" {
		t.Fatalf("path = %s; a new migration must sort after every existing one", path)
	}
	if got, _ := os.ReadFile(manual); string(got) != "-- +fletch up\nSELECT 1;\n" {
		t.Fatal("manual migration was touched")
	}
	snap, err := diff.LoadSnapshot(dir)
	if err != nil || len(snap.Tables) != 2 {
		t.Fatalf("snapshot = %+v, %v", snap, err)
	}
	if empty, err := diff.LoadSnapshot(t.TempDir()); err != nil || len(empty.Tables) != 0 {
		t.Fatalf("missing snapshot = %+v, %v", empty, err)
	}
}

func TestParseProjectSchemaSubPackage(t *testing.T) {
	sub := strings.Replace(agentsSrc, "package agents", "package schema", 1)
	s := parse(t, map[string]string{
		"modules/agents/schema/schema.go": sub,
		"modules/agents/schema/extra.go":  "package schema\n\nfunc AgentsRow() {}\n",
		"modules/listings/schema.go":      listingsSrc,
	})
	if len(s.Tables) != 2 || s.Tables[0].Module != "modules/agents" || s.Tables[1].Module != "modules/listings" {
		t.Fatalf("tables = %+v", s.Tables)
	}
	if len(s.Modules) != 2 {
		t.Fatalf("modules = %+v", s.Modules)
	}
	agents, listings := s.Modules[0], s.Modules[1]
	if agents.Dir != "modules/agents" || agents.SchemaDir != "modules/agents/schema" || agents.Package != "schema" || agents.DeclaredIn["AgentsRow"] != "extra.go" {
		t.Fatalf("agents module = %+v", agents)
	}
	if listings.Dir != "modules/listings" || listings.SchemaDir != "" {
		t.Fatalf("listings module = %+v", listings)
	}
}

func TestParseProjectRefusesBothSchemaLocations(t *testing.T) {
	root := writeProject(t, map[string]string{
		"modules/agents/schema.go":        agentsSrc,
		"modules/agents/schema/schema.go": strings.Replace(agentsSrc, "package agents", "package schema", 1),
	})
	if _, err := diff.ParseProject(root); err == nil || !strings.Contains(err.Error(), "modules/agents declares tables in both schema.go and schema/schema.go") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseProjectIgnoresUnrelatedSchemaPackage(t *testing.T) {
	s := parse(t, map[string]string{
		"modules/agents/schema.go":        agentsSrc,
		"modules/agents/schema/schema.go": "package schema\n\nconst JSONSchema = `{}`\n",
	})
	if len(s.Modules) != 1 || s.Modules[0].SchemaDir != "" || len(s.Tables) != 1 {
		t.Fatalf("modules = %+v", s.Modules)
	}
}
