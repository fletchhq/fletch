package nock_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/fletchhq/fletch/nock"
)

type listingsTable struct {
	ID      nock.Col[string]
	AgentID nock.Col[string]
	Title   nock.Col[string]
	Price   nock.Col[int64]
	Status  nock.Col[string]
}

func (listingsTable) TableName() string { return "listings" }

var listings = listingsTable{
	ID:      nock.NewCol[string]("listings", "id"),
	AgentID: nock.NewCol[string]("listings", "agent_id"),
	Title:   nock.NewCol[string]("listings", "title"),
	Price:   nock.NewCol[int64]("listings", "price"),
	Status:  nock.NewCol[string]("listings", "status"),
}

var (
	agents     = nock.T("agents")
	agentID    = nock.NewCol[string]("agents", "id")
	agentName  = nock.NewCol[string]("agents", "name")
	agentEmail = nock.NewCol[string]("agents", "email")
)

type sqlCase struct {
	name     string
	q        nock.Query
	pg, lite string
	args     []any
}

func checkSQL(t *testing.T, cases []sqlCase) {
	t.Helper()
	for _, c := range cases {
		for _, d := range []struct {
			dialect nock.Dialect
			want    string
		}{{nock.Postgres, c.pg}, {nock.SQLite, c.lite}} {
			got, args, err := c.q.ToSQL(d.dialect)
			if err != nil {
				t.Errorf("%s/%s: %v", c.name, d.dialect, err)
				continue
			}
			if got != d.want {
				t.Errorf("%s/%s:\n got: %s\nwant: %s", c.name, d.dialect, got, d.want)
			}
			if !reflect.DeepEqual(args, c.args) {
				t.Errorf("%s/%s: args = %#v, want %#v", c.name, d.dialect, args, c.args)
			}
		}
	}
}

func TestSelectSQL(t *testing.T) {
	q := ""
	checkSQL(t, []sqlCase{
		{
			name: "join where order limit",
			q: nock.Select(listings.ID, listings.Title, agentName.As("agent")).
				From(listings).
				Join(agents, listings.AgentID.EqCol(agentID)).
				Where(listings.Price.Gte(100), nock.When(q != "", listings.Title.ILike("%"+q+"%")), listings.Status.In("active", "pending")).
				OrderBy(listings.Price.Desc(), listings.ID.Asc()).
				Limit(10).Offset(20),
			pg:   `SELECT "listings"."id", "listings"."title", "agents"."name" AS "agent" FROM "listings" JOIN "agents" ON "listings"."agent_id" = "agents"."id" WHERE "listings"."price" >= $1 AND "listings"."status" IN ($2, $3) ORDER BY "listings"."price" DESC, "listings"."id" ASC LIMIT 10 OFFSET 20`,
			lite: `SELECT "listings"."id", "listings"."title", "agents"."name" AS "agent" FROM "listings" JOIN "agents" ON "listings"."agent_id" = "agents"."id" WHERE "listings"."price" >= ? AND "listings"."status" IN (?, ?) ORDER BY "listings"."price" DESC, "listings"."id" ASC LIMIT 10 OFFSET 20`,
			args: []any{int64(100), "active", "pending"},
		},
		{
			name: "ilike or isnull",
			q: nock.Select().From(listings).
				LeftJoin(agents, listings.AgentID.EqCol(agentID)).
				Where(nock.Or(listings.Title.ILike("%x%"), agentEmail.IsNull()), listings.Status.Neq("gone"), listings.Title.Like("a%")),
			pg:   `SELECT * FROM "listings" LEFT JOIN "agents" ON "listings"."agent_id" = "agents"."id" WHERE ("listings"."title" ILIKE $1 OR "agents"."email" IS NULL) AND "listings"."status" <> $2 AND "listings"."title" LIKE $3`,
			lite: `SELECT * FROM "listings" LEFT JOIN "agents" ON "listings"."agent_id" = "agents"."id" WHERE ("listings"."title" LIKE ? OR "agents"."email" IS NULL) AND "listings"."status" <> ? AND "listings"."title" LIKE ?`,
			args: []any{"%x%", "gone", "a%"},
		},
		{
			name: "raw renumbering, subquery, group by, having",
			q: nock.Select(listings.AgentID, nock.As(nock.Raw("COUNT(*)"), "n")).From(listings).
				Where(nock.Raw("COALESCE(?, 0) > ?", listings.Price, 5), listings.AgentID.InQuery(
					nock.Select(agentID).From(agents).Where(agentEmail.Like("%@x.com")))).
				GroupBy(listings.AgentID).
				Having(nock.Raw("COUNT(*) >= ?", 2)),
			pg:   `SELECT "listings"."agent_id", COUNT(*) AS "n" FROM "listings" WHERE (COALESCE("listings"."price", 0) > $1) AND "listings"."agent_id" IN (SELECT "agents"."id" FROM "agents" WHERE "agents"."email" LIKE $2) GROUP BY "listings"."agent_id" HAVING COUNT(*) >= $3`,
			lite: `SELECT "listings"."agent_id", COUNT(*) AS "n" FROM "listings" WHERE (COALESCE("listings"."price", 0) > ?) AND "listings"."agent_id" IN (SELECT "agents"."id" FROM "agents" WHERE "agents"."email" LIKE ?) GROUP BY "listings"."agent_id" HAVING COUNT(*) >= ?`,
			args: []any{5, "%@x.com", 2},
		},
		{
			name: "cte and skip locked",
			q: nock.With("cheap", nock.Select(listings.ID).From(listings).Where(listings.Price.Lt(50))).
				Select(nock.NewCol[string]("cheap", "id")).From(nock.T("cheap")).Limit(1).SkipLocked(),
			pg:   `WITH "cheap" AS (SELECT "listings"."id" FROM "listings" WHERE "listings"."price" < $1) SELECT "cheap"."id" FROM "cheap" LIMIT 1 FOR UPDATE SKIP LOCKED`,
			lite: `WITH "cheap" AS (SELECT "listings"."id" FROM "listings" WHERE "listings"."price" < ?) SELECT "cheap"."id" FROM "cheap" LIMIT 1`,
			args: []any{int64(50)},
		},
		{
			name: "raw literal question mark and quoted",
			q:    nock.Raw(`SELECT data ?? 'k', '?' FROM t WHERE a = ? AND b > ?`, 1, 2),
			pg:   `SELECT data ? 'k', '?' FROM t WHERE a = $1 AND b > $2`,
			lite: `SELECT data ? 'k', '?' FROM t WHERE a = ? AND b > ?`,
			args: []any{1, 2},
		},
		{
			name: "empty in, offset only",
			q:    nock.Select(listings.ID).From(listings).Where(listings.ID.In(), listings.Price.Lte(3), listings.Price.Gt(1)).Offset(5),
			pg:   `SELECT "listings"."id" FROM "listings" WHERE 1 = 0 AND "listings"."price" <= $1 AND "listings"."price" > $2 OFFSET 5`,
			lite: `SELECT "listings"."id" FROM "listings" WHERE 1 = 0 AND "listings"."price" <= ? AND "listings"."price" > ? LIMIT -1 OFFSET 5`,
			args: []any{int64(3), int64(1)},
		},
	})
}

type listingNew struct {
	ID    string
	Title string
	Price nock.Optional[int64]
}

func (n listingNew) Assignments() []nock.Assignment {
	return []nock.Assignment{listings.ID.Set(n.ID), listings.Title.Set(n.Title), listings.Price.SetOptional(n.Price)}
}

func TestMutationSQL(t *testing.T) {
	checkSQL(t, []sqlCase{
		{
			name: "insert rows upsert returning",
			q: nock.Insert(listings).Row(listingNew{ID: "a", Title: "A", Price: nock.Some[int64](5)}).
				Row(listingNew{ID: "b", Title: "B", Price: nock.Null[int64]()}).
				OnConflict(listings.ID).DoUpdate(listings.Title.SetExpr(nock.Excluded(listings.Title)), listings.Price.SetExpr(nock.Raw("? + 1", listings.Price))).
				Returning(listings.ID, listings.Price),
			pg:   `INSERT INTO "listings" ("id", "title", "price") VALUES ($1, $2, $3), ($4, $5, $6) ON CONFLICT ("id") DO UPDATE SET "title" = excluded."title", "price" = "listings"."price" + 1 RETURNING "id", "price"`,
			lite: `INSERT INTO "listings" ("id", "title", "price") VALUES (?, ?, ?), (?, ?, ?) ON CONFLICT ("id") DO UPDATE SET "title" = excluded."title", "price" = "listings"."price" + 1 RETURNING "id", "price"`,
			args: []any{"a", "A", int64(5), "b", "B", nil},
		},
		{
			name: "insert do nothing, unset optional dropped",
			q:    nock.Insert(listings).Row(listingNew{ID: "a", Title: "A"}).OnConflict(listings.ID).DoNothing(),
			pg:   `INSERT INTO "listings" ("id", "title") VALUES ($1, $2) ON CONFLICT ("id") DO NOTHING`,
			lite: `INSERT INTO "listings" ("id", "title") VALUES (?, ?) ON CONFLICT ("id") DO NOTHING`,
			args: []any{"a", "A"},
		},
		{
			name: "insert default values",
			q:    nock.Insert(listings).Values(),
			pg:   `INSERT INTO "listings" DEFAULT VALUES`,
			lite: `INSERT INTO "listings" DEFAULT VALUES`,
		},
		{
			name: "update",
			q:    nock.Update(listings).Set(listings.Title.Set("x"), listings.Price.SetOptional(nock.Optional[int64]{}), listings.Status.SetNull()).Where(listings.ID.Eq("a")).Returning(listings.Title),
			pg:   `UPDATE "listings" SET "title" = $1, "status" = $2 WHERE "listings"."id" = $3 RETURNING "title"`,
			lite: `UPDATE "listings" SET "title" = ?, "status" = ? WHERE "listings"."id" = ? RETURNING "title"`,
			args: []any{"x", nil, "a"},
		},
		{
			name: "delete",
			q:    nock.Delete(listings).Where(listings.Price.Lt(1), listings.Status.NotIn("keep")),
			pg:   `DELETE FROM "listings" WHERE "listings"."price" < $1 AND "listings"."status" NOT IN ($2)`,
			lite: `DELETE FROM "listings" WHERE "listings"."price" < ? AND "listings"."status" NOT IN (?)`,
			args: []any{int64(1), "keep"},
		},
		{
			name: "delete unscoped allowed",
			q:    nock.Delete(listings).AllowUnscoped(),
			pg:   `DELETE FROM "listings"`,
			lite: `DELETE FROM "listings"`,
		},
	})
}

func TestUnscopedMutationGuard(t *testing.T) {
	for name, q := range map[string]nock.Query{
		"update":           nock.Update(listings).Set(listings.Title.Set("x")),
		"delete":           nock.Delete(listings),
		"delete only when": nock.Delete(listings).Where(nock.When(false, listings.ID.Eq("a"))),
		"update empty and": nock.Update(listings).Set(listings.Title.Set("x")).Where(nock.And()),
	} {
		if _, _, err := q.ToSQL(nock.SQLite); !errors.Is(err, nock.ErrUnscopedMutation) {
			t.Errorf("%s: err = %v, want ErrUnscopedMutation", name, err)
		}
	}
}

func TestBuilderErrors(t *testing.T) {
	for name, q := range map[string]nock.Query{
		"raw too few args":   nock.Raw("a = ? AND b = ?", 1),
		"raw too many args":  nock.Raw("a = ?", 1, 2),
		"rows differ":        nock.Insert(listings).Row(listingNew{ID: "a", Title: "A"}).Row(listingNew{ID: "b", Title: "B", Price: nock.Some[int64](1)}),
		"empty update":       nock.Update(listings).Set(listings.Price.SetOptional(nock.Optional[int64]{})).Where(listings.ID.Eq("a")),
		"no rows":            nock.Insert(listings),
		"conflict no action": nock.Insert(listings).Row(listingNew{ID: "a"}).OnConflict(listings.ID).DoUpdate(),
	} {
		if _, _, err := q.ToSQL(nock.Postgres); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, _, err := nock.Select().From(listings).ToSQL("mysql"); err == nil {
		t.Error("unknown dialect accepted")
	}
}

func TestOptional(t *testing.T) {
	var unset nock.Optional[string]
	if unset.IsSet() || unset.IsNull() {
		t.Fatal("zero Optional is set")
	}
	if n := nock.Null[string](); !n.IsSet() || !n.IsNull() {
		t.Fatal("Null is not set to NULL")
	}
	if s := nock.Some("x"); !s.IsSet() || s.IsNull() || s.Value() != "x" {
		t.Fatalf("Some = %+v", s)
	}
}

func TestSnakeCase(t *testing.T) {
	for in, want := range map[string]string{"AgentID": "agent_id", "HTTPStatus": "http_status", "CreatedAt": "created_at", "ID": "id", "Line2": "line2", "URLPath": "url_path"} {
		if got := nock.SnakeCase(in); got != want {
			t.Errorf("SnakeCase(%q) = %q, want %q", in, got, want)
		}
	}
}
