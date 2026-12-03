package sqlite_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/sqlite"
)

// A SQLite table rebuild drops every index on the old table. Indexes from a
// hand-written migration must survive it, or their own down section fails.
func TestRebuildKeepsManualIndexes(t *testing.T) {
	ctx := context.Background()
	s := must(diff.ParseProject(e2eRoot))
	dir := filepath.Join(t.TempDir(), "database", "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	writeMigration(t, dir, "init", day, must(diff.LoadSnapshot(dir)), s)

	manual := day.Add(time.Minute).Format("20060102150405") + "_listings_price_manual.sql"
	sql := "-- +fletch up\nCREATE INDEX listings_price_manual ON listings(price);\n\n-- +fletch down\nDROP INDEX listings_price_manual;\n"
	if err := os.WriteFile(filepath.Join(dir, manual), []byte(sql), 0o644); err != nil {
		t.Fatal(err)
	}

	loose := cloneSchema(s)
	lt, _ := loose.Table("listings")
	title, _ := lt.Column("title")
	title.NotNull = false
	rb := writeMigration(t, dir, "loosen_title", day.Add(2*time.Minute), must(diff.LoadSnapshot(dir)), loose)
	if !rb.NoTransaction || !strings.Contains(rb.Up, `DROP TABLE "listings"`) {
		t.Fatalf("loosen_title should rebuild listings:\n%s", rb.Up)
	}

	db := sqlite.Memory(t)
	m := db.Migrator(os.DirFS(dir))
	if applied := must(m.Up(ctx)); len(applied) != 3 {
		t.Fatalf("applied = %+v", applied)
	}
	indexCount := func(name string) int64 {
		return must(nock.Scalar[int64](ctx, db, nock.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, name)))
	}
	if indexCount("listings_price_manual") != 1 {
		t.Fatal("the rebuild dropped listings_price_manual")
	}
	if indexCount("listings_active_idx") != 1 {
		t.Fatal("the rebuild lost the schema's own index")
	}
	notNull := must(nock.Scalar[int64](ctx, db, nock.Raw(`SELECT "notnull" FROM pragma_table_info('listings') WHERE name = 'title'`)))
	if notNull != 0 {
		t.Fatal("loosen_title did not drop NOT NULL")
	}

	down, err := m.Down(ctx, 2)
	if err != nil {
		t.Fatalf("Down(2): %v", err)
	}
	if len(down) != 2 || down[0].Name != "loosen_title" || down[1].Name != "listings_price_manual" {
		t.Fatalf("down = %+v", down)
	}
	if indexCount("listings_price_manual") != 0 {
		t.Fatal("rolling back the manual migration left its index")
	}
	if indexCount("listings_active_idx") != 1 {
		t.Fatal("rollback lost the schema's own index")
	}
}
