package sqlite_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/nock/schema"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/nock/sqlite/internal/e2e/database"
	shared "github.com/fletchhq/fletch/nock/sqlite/internal/e2e/database/schema"
	"github.com/fletchhq/fletch/nock/sqlite/internal/e2e/modules/agents"
	"github.com/fletchhq/fletch/nock/sqlite/internal/e2e/modules/listings"
)

type queryLog struct {
	mu     sync.Mutex
	events []nock.QueryEvent
}

func (l *queryLog) ObserveQuery(e nock.QueryEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *queryLog) mark() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.events)
}

func (l *queryLog) since(n int) []nock.QueryEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]nock.QueryEvent(nil), l.events[n:]...)
}

// must panics on err, which fails the test with the stack of the call.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestParseMatchesRuntimeDSL proves the AST reader and the DSL compiled
// into the module agree on every table.
func TestParseMatchesRuntimeDSL(t *testing.T) {
	s := must(diff.ParseProject(e2eRoot))
	var runtime []schema.TableSpec
	for mod, defs := range map[string][]*schema.TableDef{"modules/agents": agents.Tables, "modules/listings": listings.Tables, "database": database.Tables} {
		for _, d := range defs {
			spec := d.Spec()
			spec.Module = mod
			runtime = append(runtime, spec)
		}
	}
	for _, want := range runtime {
		got, ok := s.Table(want.Name)
		if !ok || !reflect.DeepEqual(*got, want) {
			t.Errorf("table %s: parsed %+v, compiled %+v", want.Name, got, want)
		}
	}
	if len(s.Tables) != len(runtime) {
		t.Fatalf("parsed %d tables, compiled %d", len(s.Tables), len(runtime))
	}
}

func writeMigration(t *testing.T, dir, name string, at time.Time, prev, next *diff.Schema, renames ...diff.Rename) *diff.Result {
	t.Helper()
	res := must(diff.Generate(prev, next, diff.Options{Dialect: diff.SQLite, Renames: renames}))
	must(diff.WriteMigration(dir, name, at, res, next))
	return res
}

func TestEndToEnd(t *testing.T) {
	ctx := context.Background()
	s := must(diff.ParseProject(e2eRoot))
	dir := filepath.Join(t.TempDir(), "database", "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

	// diff -> migration 1 -> Up.
	snap := must(diff.LoadSnapshot(dir))
	res := writeMigration(t, dir, "init", day, snap, s)
	if len(res.Changes) != 4 || res.Destructive() || res.NoTransaction {
		t.Fatalf("init changes = %+v", res.Changes)
	}
	if again := must(diff.Generate(must(diff.LoadSnapshot(dir)), s, diff.Options{Dialect: diff.SQLite})); !again.Empty() {
		t.Fatalf("after writing the snapshot the schema still differs: %+v", again.Changes)
	}

	log := &queryLog{}
	db := sqlite.Memory(t, sqlite.WithObserver(log))
	m := db.Migrator(os.DirFS(dir))
	if applied := must(m.Up(ctx)); len(applied) != 1 || applied[0].Name != "init" {
		t.Fatalf("applied = %+v", applied)
	}
	if again := must(m.Up(ctx)); len(again) != 0 {
		t.Fatalf("second Up applied %+v", again)
	}

	// Inserts through generated New structs, with RETURNING and defaults.
	alice := must(nock.One[agents.AgentsRow](ctx, db, nock.Insert(agents.Agents).
		Row(agents.AgentsNew{Email: "alice@example.com", Name: "Alice"}).
		Returning(agents.Agents.AllColumns()...)))
	if alice.ID == 0 || !alice.Active || alice.CreatedAt.IsZero() {
		t.Fatalf("alice = %+v", alice)
	}
	bob := must(nock.One[agents.AgentsRow](ctx, db, nock.Insert(agents.Agents).
		Row(agents.AgentsNew{Email: "bob@example.com", Name: "Bob", Active: nock.Some(false)}).
		Returning(agents.Agents.AllColumns()...)))

	_, err := nock.Exec(ctx, db, nock.Insert(agents.Agents).Row(agents.AgentsNew{Email: "alice@example.com", Name: "Again"}))
	if !errors.Is(err, nock.ErrUniqueViolation) {
		t.Fatalf("duplicate email: %v", err)
	}
	_, err = nock.Exec(ctx, db, nock.Insert(listings.Listings).Row(listings.ListingsNew{ID: "x", AgentID: 999, Title: "Orphan"}))
	if !errors.Is(err, nock.ErrForeignKey) {
		t.Fatalf("unknown agent: %v", err)
	}

	listed := day.Add(time.Hour)
	must(nock.Exec(ctx, db, nock.Insert(listings.Listings).
		Row(listings.ListingsNew{ID: "l1", AgentID: alice.ID, Title: "Loft", Price: nock.Some[int64](300), Status: nock.Some("active"), ListedAt: nock.Some(listed)}).
		Row(listings.ListingsNew{ID: "l2", AgentID: alice.ID, Title: "Cabin", Price: nock.Some[int64](100), Status: nock.Some("active"), ListedAt: nock.Some(listed)}).
		Row(listings.ListingsNew{ID: "l3", AgentID: bob.ID, Title: "Barn", Price: nock.Some[int64](50), Status: nock.Some("draft"), ListedAt: nock.Null[time.Time]()})))
	for i, l := range []string{"l1", "l1", "l2"} {
		must(nock.Exec(ctx, db, nock.Insert(listings.ListingPhotos).Row(listings.ListingPhotosNew{ListingID: l, URL: "p" + l, Position: nock.Some(int32(i))})))
	}
	must(nock.Exec(ctx, db, nock.Insert(shared.Settings).Row(shared.SettingsNew{Key: "theme", Value: "dark", AgentID: nock.Some(alice.ID)})))

	// Upserts.
	must(nock.Exec(ctx, db, nock.Insert(listings.Listings).
		Row(listings.ListingsNew{ID: "l2", AgentID: alice.ID, Title: "Cozy Cabin"}).
		OnConflict(listings.Listings.ID).DoUpdate(listings.Listings.Title.SetExpr(nock.Excluded(listings.Listings.Title)))))
	must(nock.Exec(ctx, db, nock.Insert(listings.Listings).
		Row(listings.ListingsNew{ID: "l3", AgentID: bob.ID, Title: "Ignored"}).
		OnConflict(listings.Listings.ID).DoNothing()))
	titles := must(nock.All[string](ctx, db, nock.Select(listings.Listings.Title).From(listings.Listings).OrderBy(listings.Listings.ID.Asc())))
	if strings.Join(titles, ",") != "Loft,Cozy Cabin,Barn" {
		t.Fatalf("titles after upserts = %v", titles)
	}

	// A join into an ad-hoc struct, with ILIKE as case-insensitive LIKE.
	type card struct {
		ID        string
		Title     string
		AgentName string
		ListedAt  *time.Time
	}
	cards := must(nock.All[card](ctx, db, nock.Select(listings.Listings.ID, listings.Listings.Title, agents.Agents.Name.As("agent_name"), listings.Listings.ListedAt).
		From(listings.Listings).
		Join(agents.Agents, listings.Listings.AgentID.EqCol(agents.Agents.ID)).
		Where(listings.Listings.Title.ILike("%CABIN%"), nock.When(true, listings.Listings.Price.Gte(100))).
		OrderBy(listings.Listings.Price.Desc())))
	if len(cards) != 1 || cards[0].ID != "l2" || cards[0].AgentName != "Alice" || cards[0].ListedAt == nil || !cards[0].ListedAt.Equal(listed) {
		t.Fatalf("cards = %+v", cards)
	}
	n := must(nock.Scalar[int64](ctx, db, nock.Select(nock.Raw("COUNT(*)")).From(listings.Listings).
		Where(listings.Listings.AgentID.InQuery(nock.Select(agents.Agents.ID).From(agents.Agents).Where(agents.Agents.Active.Eq(true))))))
	if n != 2 {
		t.Fatalf("listings of active agents = %d", n)
	}

	// Update with a generated Patch, and the unscoped guard.
	updated := must(nock.One[listings.ListingsRow](ctx, db, nock.Update(listings.Listings).
		Patch(listings.ListingsPatch{Status: nock.Some("sold"), Data: nock.Some([]byte(`{"k":1}`))}).
		Where(listings.Listings.ID.Eq("l3")).
		Returning(listings.Listings.AllColumns()...)))
	if updated.Status != "sold" || string(updated.Data) != `{"k":1}` || updated.Title != "Barn" || updated.ListedAt != nil {
		t.Fatalf("updated = %+v", updated)
	}
	before := log.mark()
	if _, err := nock.Exec(ctx, db, nock.Update(listings.Listings).Set(listings.Listings.Status.Set("gone"))); !errors.Is(err, nock.ErrUnscopedMutation) {
		t.Fatalf("unscoped update: %v", err)
	}
	if _, err := nock.Exec(ctx, db, nock.Delete(listings.Listings).Where(nock.When(false, listings.Listings.ID.Eq("l1")))); !errors.Is(err, nock.ErrUnscopedMutation) {
		t.Fatalf("unscoped delete: %v", err)
	}
	if got := log.since(before); len(got) != 0 {
		t.Fatalf("a refused mutation reached the database: %+v", got)
	}

	// Preload: one query per relation, generated same-module loaders and
	// a hand-built loader across modules.
	rows := must(nock.All[listings.ListingsRow](ctx, db, nock.Select(listings.Listings.AllColumns()...).From(listings.Listings).OrderBy(listings.Listings.ID.Asc())))
	agentOf := map[string]*agents.AgentsRow{}
	before = log.mark()
	err = nock.Preload(ctx, db, rows,
		listings.ListingsLoadListingPhotos,
		nock.BelongsTo(listings.ListingsAgentRelation, func(r *listings.ListingsRow) any { return r.AgentID },
			func(r *listings.ListingsRow, a *agents.AgentsRow) { agentOf[r.ID] = a }))
	if err != nil {
		t.Fatal(err)
	}
	if q := log.since(before); len(q) != 2 {
		t.Fatalf("preload ran %d queries, want 2 (one per relation): %+v", len(q), q)
	}
	if len(rows[0].ListingPhotos) != 2 || len(rows[1].ListingPhotos) != 1 || len(rows[2].ListingPhotos) != 0 {
		t.Fatalf("photos = %d %d %d", len(rows[0].ListingPhotos), len(rows[1].ListingPhotos), len(rows[2].ListingPhotos))
	}
	if agentOf["l1"].Name != "Alice" || agentOf["l3"].Name != "Bob" {
		t.Fatalf("agents = %+v", agentOf)
	}
	photos := must(nock.All[listings.ListingPhotosRow](ctx, db, nock.Select().From(listings.ListingPhotos)))
	if err := nock.Preload(ctx, db, photos, listings.ListingPhotosLoadListing); err != nil {
		t.Fatal(err)
	}
	for _, p := range photos {
		if p.Listing == nil || p.Listing.ID != p.ListingID {
			t.Fatalf("photo %d listing = %+v", p.ID, p.Listing)
		}
	}

	// Observer: statements carry their caller.
	if ev := log.since(before); !strings.Contains(ev[0].Caller, "e2e_test.go:") || ev[0].Op != "query" || ev[0].Duration <= 0 {
		t.Fatalf("event = %+v", ev[0])
	}

	// Transactions.
	boom := errors.New("boom")
	err = nock.Tx(ctx, db, func(tx nock.Executor) error {
		if _, err := nock.Exec(ctx, tx, nock.Delete(listings.Listings).Where(listings.Listings.ID.Eq("l1"))); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("tx err = %v", err)
	}
	if _, err := nock.One[listings.ListingsRow](ctx, db, nock.Select().From(listings.Listings).Where(listings.Listings.ID.Eq("l1"))); err != nil {
		t.Fatalf("rolled-back delete took effect: %v", err)
	}
	err = nock.ReadOnlyTx(ctx, db, func(tx nock.Executor) error {
		_, err := nock.Exec(ctx, tx, nock.Delete(listings.Listings).Where(listings.Listings.ID.Eq("l1")))
		return err
	})
	if err == nil {
		t.Fatal("a write succeeded in a read-only transaction")
	}
	err = nock.Tx(ctx, db, func(tx nock.Executor) error {
		gone := must(nock.All[string](ctx, tx, nock.Delete(listings.Listings).Where(listings.Listings.ID.Eq("l1")).Returning(listings.Listings.ID)))
		if len(gone) != 1 {
			t.Errorf("deleted %v", gone)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nock.One[listings.ListingsRow](ctx, db, nock.Select().From(listings.Listings).Where(listings.Listings.ID.Eq("l1"))); !errors.Is(err, nock.ErrNotFound) {
		t.Fatalf("committed delete: %v", err)
	}
	if n := must(nock.Scalar[int64](ctx, db, nock.Raw("SELECT COUNT(*) FROM listing_photos"))); n != 1 {
		t.Fatalf("ON DELETE CASCADE left %d photos, want 1", n)
	}

	// Rename detection: listed_at -> published_at.
	renamed := cloneSchema(s)
	lt, _ := renamed.Table("listings")
	col, _ := lt.Column("listed_at")
	col.Name = "published_at"
	cand := must(diff.Generate(must(diff.LoadSnapshot(dir)), renamed, diff.Options{Dialect: diff.SQLite}))
	if !reflect.DeepEqual(cand.RenameCandidates, []diff.Rename{{Table: "listings", From: "listed_at", To: "published_at"}}) || !cand.Destructive() {
		t.Fatalf("candidates = %+v destructive=%v", cand.RenameCandidates, cand.Destructive())
	}
	ren := writeMigration(t, dir, "rename listed_at", day.Add(time.Minute), must(diff.LoadSnapshot(dir)), renamed, diff.Rename{Table: "listings", From: "listed_at", To: "published_at"})
	if ren.Destructive() || ren.NoTransaction || !strings.Contains(ren.Up, `RENAME COLUMN "listed_at" TO "published_at"`) {
		t.Fatalf("rename migration = %+v", ren)
	}

	// A change SQLite cannot make in place: drop data, add a NOT NULL column.
	rebuilt := cloneSchema(renamed)
	lt, _ = rebuilt.Table("listings")
	var cols []schema.ColumnSpec
	for _, c := range lt.Columns {
		if c.Name != "data" {
			cols = append(cols, c)
		}
	}
	lt.Columns = append(cols, schema.Col("featured").Bool().NotNull().Default("FALSE").Spec())
	rb := writeMigration(t, dir, "drop data", day.Add(2*time.Minute), must(diff.LoadSnapshot(dir)), rebuilt)
	if !rb.NoTransaction || !rb.Destructive() || !strings.Contains(rb.Up, "__nock_new_listings") {
		t.Fatalf("rebuild migration = %+v", rb)
	}
	if applied := must(m.Up(ctx)); len(applied) != 2 {
		t.Fatalf("applied = %+v", applied)
	}
	type afterRebuild struct {
		ID          string
		Title       string
		PublishedAt *time.Time
		Featured    bool
	}
	after := must(nock.All[afterRebuild](ctx, db, nock.Raw(`SELECT id, title, published_at, featured FROM listings ORDER BY id`)))
	if len(after) != 2 || after[0].ID != "l2" || after[0].PublishedAt == nil || !after[0].PublishedAt.Equal(listed) || after[0].Featured {
		t.Fatalf("rows after rename and rebuild = %+v", after)
	}
	if n := must(nock.Scalar[int64](ctx, db, nock.Raw("SELECT COUNT(*) FROM listing_photos"))); n != 1 {
		t.Fatalf("rebuilding listings cascaded into its photos: %d left", n)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO listings (id, agent_id, title) VALUES ('l9', 999, 'x')`); !errors.Is(err, nock.ErrForeignKey) {
		t.Fatalf("foreign keys are off after the rebuild: %v", err)
	}
	if n := must(nock.Scalar[int64](ctx, db, nock.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'listings_active_idx'`))); n != 1 {
		t.Fatal("the rebuild lost the table's indexes")
	}

	// Status, Down, and Up again.
	st := must(m.Status(ctx))
	if len(st) != 3 || st[2].Status != migrate.StatusApplied || st[2].Drift || st[0].AppliedAt.IsZero() {
		t.Fatalf("status = %+v", st)
	}
	if down := must(m.Down(ctx, 2)); len(down) != 2 || down[0].Name != "drop_data" || down[1].Name != "rename_listed_at" {
		t.Fatalf("down = %+v", down)
	}
	if v := must(nock.Scalar[int64](ctx, db, nock.Raw(`SELECT COUNT(*) FROM pragma_table_info('listings') WHERE name IN ('listed_at', 'data')`))); v != 2 {
		t.Fatalf("down did not restore listed_at and data (%d of 2)", v)
	}
	st = must(m.Status(ctx))
	if st[1].Status != migrate.StatusPending || st[2].Status != migrate.StatusPending {
		t.Fatalf("status after down = %+v", st)
	}
	if applied := must(m.Up(ctx)); len(applied) != 2 {
		t.Fatalf("re-up applied %+v", applied)
	}

	// Checksum drift.
	files, _ := filepath.Glob(filepath.Join(dir, "*_init.sql"))
	orig := must(os.ReadFile(files[0]))
	if err := os.WriteFile(files[0], append(orig, []byte("\n-- edited\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	st = must(m.Status(ctx))
	if !st[0].Drift || st[1].Drift {
		t.Fatalf("drift = %+v", st)
	}
	if _, err := m.Up(ctx); !errors.Is(err, migrate.ErrChecksumDrift) {
		t.Fatalf("Up with drift: %v", err)
	}
	if _, err := db.Migrator(os.DirFS(dir), migrate.WithAllowDrift()).Up(ctx); err != nil {
		t.Fatalf("Up WithAllowDrift: %v", err)
	}
	if err := os.WriteFile(files[0], orig, 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}

	// Fresh and Seed.
	if _, err := m.Fresh(ctx, migrate.FreshOptions{IsProduction: true}); !errors.Is(err, migrate.ErrProduction) {
		t.Fatalf("Fresh in production: %v", err)
	}
	if applied := must(m.Fresh(ctx, migrate.FreshOptions{})); len(applied) != 3 {
		t.Fatalf("fresh applied %d", len(applied))
	}
	if n := must(nock.Scalar[int64](ctx, db, nock.Select(nock.Raw("COUNT(*)")).From(agents.Agents))); n != 0 {
		t.Fatalf("fresh kept %d agents", n)
	}
	err = m.Seed(ctx, migrate.SeederFunc(func(ctx context.Context, tx nock.Executor) error {
		_, err := nock.Exec(ctx, tx, nock.Insert(agents.Agents).Row(agents.AgentsNew{Email: "seed@example.com", Name: "Seed"}))
		return err
	}))
	if err != nil {
		t.Fatal(err)
	}
	if n := must(nock.Scalar[int64](ctx, db, nock.Select(nock.Raw("COUNT(*)")).From(agents.Agents))); n != 1 {
		t.Fatalf("seeded %d agents", n)
	}

	// Template clones are isolated.
	tpl := must(sqlite.NewTemplate(ctx, os.DirFS(dir)))
	a, b := tpl.Clone(t), tpl.Clone(t)
	must(nock.Exec(ctx, a, nock.Insert(agents.Agents).Row(agents.AgentsNew{Email: "a@example.com", Name: "A"})))
	if n := must(nock.Scalar[int64](ctx, b, nock.Raw("SELECT COUNT(*) FROM agents"))); n != 0 {
		t.Fatalf("clone b sees %d rows of clone a", n)
	}
	if st := must(b.Migrator(os.DirFS(dir)).Status(ctx)); st[2].Status != migrate.StatusApplied {
		t.Fatalf("clone status = %+v", st)
	}
}

func cloneSchema(s *diff.Schema) *diff.Schema {
	b, _ := diff.MarshalSnapshot(s)
	out, _ := diff.UnmarshalSnapshot(b)
	out.Modules = s.Modules
	return out
}
