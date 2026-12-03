package sqlite_test

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/schema"
	"github.com/fletchhq/fletch/nock/sqlite"
)

type postsTable struct {
	ID        nock.Col[int64]
	Author    nock.Col[string]
	Title     nock.Col[string]
	Slug      nock.Col[string]
	DeletedAt nock.Col[time.Time]
	CreatedAt nock.Col[time.Time]
}

func (postsTable) TableName() string { return "posts" }

var posts = postsTable{
	ID:        nock.NewCol[int64]("posts", "id"),
	Author:    nock.NewCol[string]("posts", "author"),
	Title:     nock.NewCol[string]("posts", "title"),
	Slug:      nock.NewCol[string]("posts", "slug"),
	DeletedAt: nock.NewCol[time.Time]("posts", "deleted_at"),
	CreatedAt: nock.NewCol[time.Time]("posts", "created_at"),
}

type post struct {
	ID    int64
	Title string
}

// postsDB migrates a posts table declared with the new index forms and
// fills it with 25 rows, created one hour apart from base.
func postsDB(t *testing.T, base time.Time) *sqlite.DB {
	t.Helper()
	ctx := context.Background()
	td := schema.Table("posts",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Col("author").Text().NotNull(),
		schema.Col("title").Text().NotNull(),
		schema.Col("slug").Text().NotNull(),
		schema.Col("deleted_at").Timestamptz(),
		schema.Col("created_at").Timestamptz().NotNull(),
	).IndexNamed("posts_author_index", "author").
		UniquePartialIndex("posts_live_slug_key", "deleted_at IS NULL", "slug")
	s := &diff.Schema{Tables: []schema.TableSpec{td.Spec()}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMigration(t, dir, "posts", base, nil, s)
	db := sqlite.Memory(t)
	must(db.Migrator(os.DirFS(dir)).Up(ctx))

	titles := []string{"100% Go", "snake_case tips", `C:\paths`, "Hello World", "hello again"}
	for i := range 25 {
		title := titles[i%len(titles)]
		if i >= len(titles) {
			title = "post"
		}
		author := "ann"
		if i%2 == 1 {
			author = "bob"
		}
		must(nock.Exec(ctx, db, nock.Insert(posts).Values(
			posts.ID.Set(int64(i+1)), posts.Author.Set(author), posts.Title.Set(title),
			posts.Slug.Set("slug-"+string(rune('a'+i))), posts.CreatedAt.Set(base.Add(time.Duration(i)*time.Hour)),
		)))
	}
	return db
}

func TestCountPaginateAndSortOnSQLite(t *testing.T) {
	ctx := context.Background()
	db := postsDB(t, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))

	bob := nock.Select(posts.ID, posts.Title).From(posts).Where(posts.Author.Eq("bob")).OrderBy(posts.ID.Asc())
	if n := must(nock.Count(ctx, db, bob)); n != 12 {
		t.Fatalf("Count(bob) = %d, want 12", n)
	}
	if n := must(nock.Count(ctx, db, nock.Select(posts.Author).Distinct().From(posts))); n != 2 {
		t.Fatalf("Count(distinct author) = %d, want 2", n)
	}
	if n := must(nock.Count(ctx, db, nock.Select(posts.Author).From(posts).GroupBy(posts.Author).Having(nock.Raw("COUNT(*) > ?", 12)))); n != 1 {
		t.Fatalf("Count(grouped) = %d, want 1", n)
	}
	type perAuthor struct {
		Author string
		N      int64
		Sum    int64
	}
	stats := must(nock.All[perAuthor](ctx, db, nock.Select(posts.Author, nock.As(nock.CountAll(), "n"), nock.As(nock.Sum(posts.ID), "sum")).
		From(posts).GroupBy(posts.Author).OrderBy(posts.Author.Asc())))
	if len(stats) != 2 || stats[0] != (perAuthor{"ann", 13, 169}) || stats[1] != (perAuthor{"bob", 12, 156}) {
		t.Fatalf("stats = %+v", stats)
	}

	page := must(nock.Paginate[post](ctx, db, bob, 2, 5))
	if page.Total != 12 || page.TotalPages != 3 || !page.HasPrev || !page.HasNext || len(page.Items) != 5 || page.Items[0].ID != 12 {
		t.Fatalf("page 2 = %+v", page)
	}
	last := must(nock.Paginate[post](ctx, db, bob, 3, 5))
	if len(last.Items) != 2 || last.HasNext {
		t.Fatalf("page 3 = %+v", last)
	}
	past := must(nock.Paginate[post](ctx, db, bob, 9, 5))
	if past.Items == nil || len(past.Items) != 0 || past.Total != 12 {
		t.Fatalf("past the end = %+v", past)
	}

	sorts := nock.SortMap{"id": posts.ID, "title": posts.Title}
	q := nock.Select(posts.ID, posts.Title).From(posts).Where(posts.ID.Lte(3)).OrderBy(sorts.Orders("-id;DROP TABLE posts,-id", posts.ID.Asc())...)
	if got := must(nock.All[post](ctx, db, q)); len(got) != 3 || got[0].ID != 3 {
		t.Fatalf("sorted = %+v", got)
	}
}

func TestSafeLikeOnSQLite(t *testing.T) {
	ctx := context.Background()
	db := postsDB(t, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	titles := func(e nock.Expr) []string {
		return must(nock.All[string](ctx, db, nock.Select(posts.Title).From(posts).Where(e).OrderBy(posts.ID.Asc())))
	}
	for name, c := range map[string]struct {
		e    nock.Expr
		want []string
	}{
		"percent is literal":     {posts.Title.Contains("0%"), []string{"100% Go"}},
		"underscore is literal":  {posts.Title.Contains("e_c"), []string{"snake_case tips"}},
		"backslash is literal":   {posts.Title.HasPrefix(`C:\`), []string{`C:\paths`}},
		"suffix":                 {posts.Title.HasSuffix("World"), []string{"Hello World"}},
		"fold contains":          {posts.Title.ContainsFold("HELLO"), []string{"Hello World", "hello again"}},
		"fold prefix":            {posts.Title.HasPrefixFold("hElLo w"), []string{"Hello World"}},
		"fold suffix":            {posts.Title.HasSuffixFold("AGAIN"), []string{"hello again"}},
		"wildcards match none":   {posts.Title.Contains("%"), []string{"100% Go"}},
		"underscore alone":       {posts.Title.Contains("_"), []string{"snake_case tips"}},
		"no match for raw _ pat": {posts.Title.HasPrefix("_"), nil},
	} {
		got := titles(c.e)
		if len(got) != len(c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: got %q, want %q", name, got, c.want)
			}
		}
	}
}

func TestAggregateTimesAndNotFoundOnSQLite(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 1, 8, 0, 0, 123456000, time.UTC)
	db := postsDB(t, base)

	var raw any
	if err := db.StdDB().QueryRowContext(ctx, `SELECT MIN(created_at) FROM posts`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if _, isText := raw.(string); !isText {
		t.Fatalf("MIN(created_at) came back as %T; this test expects SQLite's text", raw)
	}

	first := must(nock.Scalar[time.Time](ctx, db, nock.Select(nock.Min(posts.CreatedAt)).From(posts)))
	if !first.Equal(base) {
		t.Fatalf("MIN(created_at) = %v, want %v", first, base)
	}
	last := must(nock.Scalar[nock.Time](ctx, db, nock.Select(nock.Max(posts.CreatedAt)).From(posts)))
	if want := base.Add(24 * time.Hour); !last.Equal(want) {
		t.Fatalf("MAX(created_at) = %v, want %v", last.Time, want)
	}
	none := must(nock.Scalar[nock.NullTime](ctx, db, nock.Select(nock.Max(posts.CreatedAt)).From(posts).Where(posts.Author.Eq("nobody"))))
	if none.Valid {
		t.Fatalf("MAX over no rows = %+v", none)
	}
	ptr := must(nock.Scalar[*time.Time](ctx, db, nock.Select(nock.Max(posts.DeletedAt)).From(posts)))
	if ptr != nil {
		t.Fatalf("MAX(deleted_at) = %v, want nil", ptr)
	}
	type span struct {
		Author string
		First  time.Time
		Last   *time.Time
	}
	spans := must(nock.All[span](ctx, db, nock.Select(posts.Author, nock.As(nock.Min(posts.CreatedAt), "first"), nock.As(nock.Max(posts.CreatedAt), "last")).
		From(posts).GroupBy(posts.Author).OrderBy(posts.Author.Asc())))
	if len(spans) != 2 || !spans[1].First.Equal(base.Add(time.Hour)) || spans[1].Last == nil || !spans[1].Last.Equal(base.Add(23*time.Hour)) {
		t.Fatalf("spans = %+v", spans)
	}

	_, err := nock.One[post](ctx, db, nock.Select(posts.ID, posts.Title).From(posts).Where(posts.ID.Eq(999)))
	var nf interface{ NotFound() bool }
	if !errors.Is(err, nock.ErrNotFound) || !errors.As(err, &nf) || !nf.NotFound() {
		t.Fatalf("One on no row = %v", err)
	}
}

func TestUniquePartialIndexAndWrapTxOnSQLite(t *testing.T) {
	ctx := context.Background()
	db := postsDB(t, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	names := must(nock.All[string](ctx, db, nock.Raw(`SELECT name FROM sqlite_master WHERE type = 'index' AND name LIKE 'posts_%' ORDER BY name`)))
	if len(names) != 2 || names[0] != "posts_author_index" || names[1] != "posts_live_slug_key" {
		t.Fatalf("indexes = %q", names)
	}
	dup := func(ex nock.Executor, id int64) error {
		_, err := nock.Exec(ctx, ex, nock.Insert(posts).Values(posts.ID.Set(id), posts.Author.Set("ann"), posts.Title.Set("dup"),
			posts.Slug.Set("slug-a"), posts.CreatedAt.Set(time.Now())))
		return err
	}
	if err := dup(db, 100); !errors.Is(err, nock.ErrUniqueViolation) {
		t.Fatalf("live duplicate slug: %v", err)
	}
	must(nock.Exec(ctx, db, nock.Update(posts).Set(posts.DeletedAt.Set(time.Now())).Where(posts.Slug.Eq("slug-a"))))

	tx, err := db.StdDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	wtx := nock.WrapTx(tx, nock.SQLite, nock.WithErrorMapper(sqlite.NormalizeError))
	if wtx.Dialect() != nock.SQLite || wtx.StdTx() != tx {
		t.Fatal("WrapTx lost its dialect or tx")
	}
	if err := dup(wtx, 101); err != nil {
		t.Fatalf("slug of a deleted post should be free: %v", err)
	}
	if err := dup(wtx, 102); !errors.Is(err, nock.ErrUniqueViolation) {
		t.Fatalf("WrapTx did not map the unique violation: %v", err)
	}
	if n := must(nock.Count(ctx, wtx, nock.Select().From(posts).Where(posts.Slug.Eq("slug-a")))); n != 2 {
		t.Fatalf("count in tx = %d", n)
	}
	if err := wtx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n := must(nock.Count(ctx, db, nock.Select().From(posts).Where(posts.Slug.Eq("slug-a")))); n != 1 {
		t.Fatalf("count after rollback = %d", n)
	}
}

func TestUngroupedAggregateCountAndOverflowOnSQLite(t *testing.T) {
	ctx := context.Background()
	db := postsDB(t, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	three := posts.ID.Lte(3)

	agg := nock.Select(nock.Sum(posts.ID)).From(posts).Where(three)
	if n := must(nock.Count(ctx, db, agg)); n != 1 {
		t.Fatalf("Count(Sum) = %d, want 1", n)
	}
	raw := nock.Select(nock.Raw("MAX(id)")).From(posts).Where(three)
	if n := must(nock.Count(ctx, db, raw)); n != 1 {
		t.Fatalf("Count(Raw aggregate) = %d, want 1", n)
	}
	if n := must(nock.Count(ctx, db, nock.Select(posts.ID).From(posts).Where(three))); n != 3 {
		t.Fatalf("Count(plain) = %d, want 3", n)
	}
	page := must(nock.Paginate[int64](ctx, db, agg, 1, 10))
	if page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("Paginate(Sum) = %+v", page)
	}

	plain := nock.Select(posts.ID, posts.Title).From(posts).Where(three).OrderBy(posts.ID.Asc())
	huge := must(nock.Paginate[post](ctx, db, plain, math.MaxInt, 2))
	if huge.Items == nil || len(huge.Items) != 0 || huge.Total != 3 {
		t.Fatalf("Paginate(MaxInt) = %+v", huge)
	}
}

func TestMovedNamedIndexMigratesUpAndDownOnSQLite(t *testing.T) {
	ctx := context.Background()
	tables := func(onZebra bool) *diff.Schema {
		apple := schema.Table("apple", schema.Col("id").BigInt().PrimaryKey(), schema.Col("active").Bool().NotNull())
		zebra := schema.Table("zebra", schema.Col("id").BigInt().PrimaryKey(), schema.Col("active").Bool().NotNull())
		if onZebra {
			zebra.UniqueNamed("active_idx", "active")
		} else {
			apple.UniqueNamed("active_idx", "active")
		}
		s := &diff.Schema{Tables: []schema.TableSpec{apple.Spec(), zebra.Spec()}}
		if err := s.Validate(); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before, after := tables(true), tables(false)
	dir := filepath.Join(t.TempDir(), "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	writeMigration(t, dir, "init", day, nil, before)
	mv := writeMigration(t, dir, "move_idx", day.Add(time.Minute), before, after)
	if i, j := strings.Index(mv.Up, `DROP INDEX`), strings.Index(mv.Up, `CREATE UNIQUE INDEX`); i < 0 || j < 0 || i > j {
		t.Fatalf("up must drop before create:\n%s", mv.Up)
	}
	if i, j := strings.Index(mv.Down, `DROP INDEX`), strings.Index(mv.Down, `CREATE UNIQUE INDEX`); i < 0 || j < 0 || i > j {
		t.Fatalf("down must drop before create:\n%s", mv.Down)
	}

	db := sqlite.Memory(t)
	m := db.Migrator(os.DirFS(dir))
	if applied := must(m.Up(ctx)); len(applied) != 2 {
		t.Fatalf("applied = %+v", applied)
	}
	onTable := func() string {
		return must(nock.Scalar[string](ctx, db, nock.Raw(`SELECT tbl_name FROM sqlite_master WHERE type = 'index' AND name = 'active_idx'`)))
	}
	if got := onTable(); got != "apple" {
		t.Fatalf("after up, active_idx on %q", got)
	}
	if _, err := m.Down(ctx, 1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := onTable(); got != "zebra" {
		t.Fatalf("after down, active_idx on %q", got)
	}
}
