package nock_test

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock"
)

func TestAggregateAndCountSQL(t *testing.T) {
	filtered := nock.Select(listings.ID, listings.Title).From(listings).
		Where(listings.Status.Eq("active")).
		OrderBy(listings.Price.Desc()).Limit(10).Offset(20).ForUpdate()
	grouped := nock.Select(listings.AgentID).From(listings).Where(listings.Price.Gt(1)).GroupBy(listings.AgentID)
	checkSQL(t, []sqlCase{
		{
			name: "aggregates",
			q: nock.Select(nock.CountAll(), nock.CountCol(listings.Price), nock.CountDistinct(listings.AgentID),
				nock.Sum(listings.Price), nock.Avg(listings.Price), nock.Min(listings.Price), nock.As(nock.Max(listings.Price), "top"),
				nock.Coalesce(nock.Sum(listings.Price), 0)).From(listings),
			pg:   `SELECT COUNT(*), COUNT("listings"."price"), COUNT(DISTINCT "listings"."agent_id"), SUM("listings"."price"), AVG("listings"."price"), MIN("listings"."price"), MAX("listings"."price") AS "top", COALESCE(SUM("listings"."price"), $1) FROM "listings"`,
			lite: `SELECT COUNT(*), COUNT("listings"."price"), COUNT(DISTINCT "listings"."agent_id"), SUM("listings"."price"), AVG("listings"."price"), MIN("listings"."price"), MAX("listings"."price") AS "top", COALESCE(SUM("listings"."price"), ?) FROM "listings"`,
			args: []any{0},
		},
		{
			name: "count drops order limit offset and locks",
			q:    filtered.CountQuery(),
			pg:   `SELECT COUNT(*) FROM "listings" WHERE "listings"."status" = $1`,
			lite: `SELECT COUNT(*) FROM "listings" WHERE "listings"."status" = ?`,
			args: []any{"active"},
		},
		{
			name: "count of grouped query is a subquery",
			q:    grouped.CountQuery(),
			pg:   `SELECT COUNT(*) FROM (SELECT "listings"."agent_id" FROM "listings" WHERE "listings"."price" > $1 GROUP BY "listings"."agent_id") AS "nock_count"`,
			lite: `SELECT COUNT(*) FROM (SELECT "listings"."agent_id" FROM "listings" WHERE "listings"."price" > ? GROUP BY "listings"."agent_id") AS "nock_count"`,
			args: []any{int64(1)},
		},
		{
			name: "count of distinct with cte keeps the cte outside",
			q: nock.With("c", nock.Select(listings.AgentID).From(listings)).
				Select(nock.NewCol[string]("c", "agent_id")).Distinct().From(nock.T("c")).CountQuery(),
			pg:   `WITH "c" AS (SELECT "listings"."agent_id" FROM "listings") SELECT COUNT(*) FROM (SELECT DISTINCT "c"."agent_id" FROM "c") AS "nock_count"`,
			lite: `WITH "c" AS (SELECT "listings"."agent_id" FROM "listings") SELECT COUNT(*) FROM (SELECT DISTINCT "c"."agent_id" FROM "c") AS "nock_count"`,
		},
	})
	sql, _, _ := filtered.ToSQL(nock.Postgres)
	if want := `SELECT "listings"."id", "listings"."title" FROM "listings" WHERE "listings"."status" = $1 ORDER BY "listings"."price" DESC LIMIT 10 OFFSET 20 FOR UPDATE`; sql != want {
		t.Errorf("CountQuery changed the original query:\n got: %s\nwant: %s", sql, want)
	}
}

func TestEscapeLike(t *testing.T) {
	for in, want := range map[string]string{
		"plain":     "plain",
		"50%":       `50\%`,
		"a_b":       `a\_b`,
		`c:\dir`:    `c:\\dir`,
		`%_\`:       `\%\_\\`,
		"":          "",
		"héllo_wör": `héllo\_wör`,
	} {
		if got := nock.EscapeLike(in); got != want {
			t.Errorf("EscapeLike(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSafeLikeSQL(t *testing.T) {
	checkSQL(t, []sqlCase{
		{
			name: "contains prefix suffix",
			q:    nock.Select().From(listings).Where(listings.Title.Contains("50%_off"), listings.Status.HasPrefix("ac"), listings.ID.HasSuffix(`\x`)),
			pg:   `SELECT * FROM "listings" WHERE "listings"."title" LIKE $1 ESCAPE '\' AND "listings"."status" LIKE $2 ESCAPE '\' AND "listings"."id" LIKE $3 ESCAPE '\'`,
			lite: `SELECT * FROM "listings" WHERE "listings"."title" LIKE ? ESCAPE '\' AND "listings"."status" LIKE ? ESCAPE '\' AND "listings"."id" LIKE ? ESCAPE '\'`,
			args: []any{`%50\%\_off%`, "ac%", `%\\x`},
		},
		{
			name: "fold forms",
			q:    nock.Select().From(listings).Where(nock.Or(listings.Title.ContainsFold("Big_Lot"), listings.Title.HasPrefixFold("A"), listings.Title.HasSuffixFold("Z"))),
			pg:   `SELECT * FROM "listings" WHERE ("listings"."title" ILIKE $1 ESCAPE '\' OR "listings"."title" ILIKE $2 ESCAPE '\' OR "listings"."title" ILIKE $3 ESCAPE '\')`,
			lite: `SELECT * FROM "listings" WHERE (LOWER("listings"."title") LIKE LOWER(?) ESCAPE '\' OR LOWER("listings"."title") LIKE LOWER(?) ESCAPE '\' OR LOWER("listings"."title") LIKE LOWER(?) ESCAPE '\')`,
			args: []any{`%Big\_Lot%`, "A%", "%Z"},
		},
	})
}

func TestPageAndMeta(t *testing.T) {
	checkSQL(t, []sqlCase{
		{
			name: "page 3 of 25",
			q:    nock.Select(listings.ID).From(listings).OrderBy(listings.ID.Asc()).Page(3, 25),
			pg:   `SELECT "listings"."id" FROM "listings" ORDER BY "listings"."id" ASC LIMIT 25 OFFSET 50`,
			lite: `SELECT "listings"."id" FROM "listings" ORDER BY "listings"."id" ASC LIMIT 25 OFFSET 50`,
		},
		{
			name: "clamped",
			q:    nock.Select(listings.ID).From(listings).Page(-4, 5000),
			pg:   `SELECT "listings"."id" FROM "listings" LIMIT 100`,
			lite: `SELECT "listings"."id" FROM "listings" LIMIT 100`,
		},
	})
	for _, c := range []struct {
		page, per int
		total     int64
		want      nock.PageMeta
	}{
		{1, 10, 0, nock.PageMeta{Page: 1, PerPage: 10}},
		{1, 10, 10, nock.PageMeta{Page: 1, PerPage: 10, Total: 10, TotalPages: 1}},
		{2, 10, 21, nock.PageMeta{Page: 2, PerPage: 10, Total: 21, TotalPages: 3, HasPrev: true, HasNext: true}},
		{3, 10, 21, nock.PageMeta{Page: 3, PerPage: 10, Total: 21, TotalPages: 3, HasPrev: true}},
		{9, 10, 21, nock.PageMeta{Page: 9, PerPage: 10, Total: 21, TotalPages: 3, HasPrev: true}},
		{0, 0, 45, nock.PageMeta{Page: 1, PerPage: nock.DefaultPerPage, Total: 45, TotalPages: 3, HasNext: true}},
	} {
		if got := nock.NewPageMeta(c.page, c.per, c.total); got != c.want {
			t.Errorf("NewPageMeta(%d, %d, %d) = %+v, want %+v", c.page, c.per, c.total, got, c.want)
		}
	}
}

func TestSortMap(t *testing.T) {
	sorts := nock.SortMap{"price": listings.Price, "title": listings.Title}
	fallback := listings.ID.Desc()
	for param, want := range map[string]string{
		"-price,title":           `"listings"."price" DESC, "listings"."title" ASC`,
		" title , -price ":       `"listings"."title" ASC, "listings"."price" DESC`,
		"price,-price,title":     `"listings"."price" ASC, "listings"."title" ASC`,
		"id; DROP TABLE x,price": `"listings"."price" ASC`,
		"":                       `"listings"."id" DESC`,
		"nope,-also_nope":        `"listings"."id" DESC`,
	} {
		q := nock.Select(listings.ID).From(listings).OrderBy(sorts.Orders(param, fallback)...)
		got, _, err := q.ToSQL(nock.Postgres)
		if err != nil {
			t.Fatal(err)
		}
		if w := `SELECT "listings"."id" FROM "listings" ORDER BY ` + want; got != w {
			t.Errorf("Orders(%q):\n got: %s\nwant: %s", param, got, w)
		}
	}
}

func TestErrNotFoundIsNotFound(t *testing.T) {
	var nf interface{ NotFound() bool }
	wrapped := errors.Join(errors.New("loading listing"), nock.ErrNotFound)
	if !errors.As(wrapped, &nf) || !nf.NotFound() {
		t.Fatal("ErrNotFound does not answer NotFound() through a wrap")
	}
	if !errors.Is(wrapped, nock.ErrNotFound) || nock.ErrNotFound.Error() != "nock: not found" {
		t.Fatalf("ErrNotFound = %v", nock.ErrNotFound)
	}
	if errors.As(nock.ErrUniqueViolation, &nf) {
		t.Fatal("ErrUniqueViolation answers NotFound")
	}
}

func TestNockTimeScanners(t *testing.T) {
	want := time.Date(2026, 12, 2, 11, 52, 36, 5418000, time.UTC)
	for _, src := range []any{
		"2026-12-02 11:52:36.005418+00:00",
		"2026-12-02T04:52:36.005418-07:00",
		[]byte("2026-12-02 11:52:36.005418"),
		"2026-12-02 11:52:36.005418 +0000 UTC m=+0.000012345",
		want,
	} {
		got, err := nock.ScanTime(src)
		if err != nil || !got.Equal(want) {
			t.Errorf("ScanTime(%v) = %v, %v", src, got, err)
		}
	}
	for _, bad := range []any{"yesterday", int64(5), nil} {
		if _, err := nock.ScanTime(bad); err == nil {
			t.Errorf("ScanTime(%v) accepted", bad)
		}
	}
	var tm nock.Time
	if err := tm.Scan("2026-12-02"); err != nil || tm.Day() != 2 {
		t.Fatalf("Time.Scan = %v %v", tm, err)
	}
	if err := tm.Scan(nil); err == nil {
		t.Fatal("Time.Scan(nil) accepted")
	}
	var n nock.NullTime
	if err := n.Scan(nil); err != nil || n.Valid {
		t.Fatalf("NullTime.Scan(nil) = %+v %v", n, err)
	}
	if v, _ := n.Value(); v != nil {
		t.Fatalf("NULL NullTime.Value = %v", v)
	}
	if err := n.Scan("2026-12-02 11:52:36"); err != nil || !n.Valid {
		t.Fatalf("NullTime.Scan = %+v %v", n, err)
	}
	if v, _ := n.Value(); !reflect.DeepEqual(v, n.Time) {
		t.Fatalf("NullTime.Value = %v", v)
	}
}

func TestNewPageMetaDoesNotOverflow(t *testing.T) {
	m := nock.NewPageMeta(1, 2, math.MaxInt64)
	if m.TotalPages <= 0 || !m.HasNext {
		t.Fatalf("meta = %+v", m)
	}
}

func TestCountQueryWrapsHaving(t *testing.T) {
	id := nock.NewCol[int64]("items", "id")
	q := nock.Select(id).From(nock.T("items")).Having(nock.Raw("COUNT(*) > 1"))
	for _, d := range []nock.Dialect{nock.SQLite, nock.Postgres} {
		got, _, err := q.CountQuery().ToSQL(d)
		if err != nil {
			t.Fatalf("%v: %v", d, err)
		}
		if !strings.Contains(got, `AS "nock_count"`) {
			t.Fatalf("%v: CountQuery did not wrap HAVING query: %s", d, got)
		}
	}
}
