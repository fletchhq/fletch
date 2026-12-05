package nock_test

import (
	"errors"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock"
)

var (
	posts        = nock.T("posts")
	postID       = nock.NewCol[int64]("posts", "id")
	postTitle    = nock.NewCol[string]("posts", "title")
	postDeleted  = nock.NewCol[time.Time]("posts", "deleted_at")
	deletionTime = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
)

func TestSoftDeleteSQL(t *testing.T) {
	checkSQL(t, []sqlCase{
		{
			name: "active only is the default scope",
			q:    nock.ApplyTrashScope(nock.Select(postID).From(posts), postDeleted, nock.TrashScope(0)),
			pg:   `SELECT "posts"."id" FROM "posts" WHERE "posts"."deleted_at" IS NULL`,
			lite: `SELECT "posts"."id" FROM "posts" WHERE "posts"."deleted_at" IS NULL`,
		},
		{
			name: "with trashed adds nothing",
			q:    nock.ApplyTrashScope(nock.Select(postID).From(posts).Where(postTitle.Eq("a")), postDeleted, nock.WithTrashed),
			pg:   `SELECT "posts"."id" FROM "posts" WHERE "posts"."title" = $1`,
			lite: `SELECT "posts"."id" FROM "posts" WHERE "posts"."title" = ?`,
			args: []any{"a"},
		},
		{
			name: "only trashed",
			q:    nock.Select(postID).From(posts).Where(postTitle.Eq("a"), nock.OnlyTrashed.Where(postDeleted)),
			pg:   `SELECT "posts"."id" FROM "posts" WHERE "posts"."title" = $1 AND "posts"."deleted_at" IS NOT NULL`,
			lite: `SELECT "posts"."id" FROM "posts" WHERE "posts"."title" = ? AND "posts"."deleted_at" IS NOT NULL`,
			args: []any{"a"},
		},
		{
			name: "unknown scope hides trashed rows",
			q:    nock.Select(postID).From(posts).Where(nock.TrashScope(9).Where(postDeleted)),
			pg:   `SELECT "posts"."id" FROM "posts" WHERE "posts"."deleted_at" IS NULL`,
			lite: `SELECT "posts"."id" FROM "posts" WHERE "posts"."deleted_at" IS NULL`,
		},
		{
			name: "soft delete keeps the first deletion time",
			q:    nock.SoftDelete(posts, postDeleted, deletionTime).Where(postID.In(1, 2)),
			pg:   `UPDATE "posts" SET "deleted_at" = $1 WHERE "posts"."id" IN ($2, $3) AND "posts"."deleted_at" IS NULL`,
			lite: `UPDATE "posts" SET "deleted_at" = ? WHERE "posts"."id" IN (?, ?) AND "posts"."deleted_at" IS NULL`,
			args: []any{deletionTime, int64(1), int64(2)},
		},
		{
			name: "restore",
			q:    nock.Restore(posts, postDeleted).Where(postID.Eq(1)),
			pg:   `UPDATE "posts" SET "deleted_at" = $1 WHERE "posts"."id" = $2 AND "posts"."deleted_at" IS NOT NULL`,
			lite: `UPDATE "posts" SET "deleted_at" = ? WHERE "posts"."id" = ? AND "posts"."deleted_at" IS NOT NULL`,
			args: []any{nil, int64(1)},
		},
		{
			name: "restore everything when meant",
			q:    nock.Restore(posts, postDeleted).AllowUnscoped(),
			pg:   `UPDATE "posts" SET "deleted_at" = $1 WHERE "posts"."deleted_at" IS NOT NULL`,
			lite: `UPDATE "posts" SET "deleted_at" = ? WHERE "posts"."deleted_at" IS NOT NULL`,
			args: []any{nil},
		},
		{
			name: "force delete",
			q:    nock.ForceDelete(posts).Where(postID.Eq(1)),
			pg:   `DELETE FROM "posts" WHERE "posts"."id" = $1`,
			lite: `DELETE FROM "posts" WHERE "posts"."id" = ?`,
			args: []any{int64(1)},
		},
	})
}

func TestSoftDeleteKeepsUnscopedGuard(t *testing.T) {
	for name, q := range map[string]nock.Query{
		"soft delete":  nock.SoftDelete(posts, postDeleted, deletionTime),
		"restore":      nock.Restore(posts, postDeleted),
		"force delete": nock.ForceDelete(posts),
		"when only":    nock.SoftDelete(posts, postDeleted, deletionTime).Where(nock.When(false, postID.Eq(1))),
	} {
		if _, _, err := q.ToSQL(nock.Postgres); !errors.Is(err, nock.ErrUnscopedMutation) {
			t.Errorf("%s: err = %v, want ErrUnscopedMutation", name, err)
		}
	}
}
