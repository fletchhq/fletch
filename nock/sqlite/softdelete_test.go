package sqlite_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock"
)

func TestSoftDeleteRestoreAndForceDeleteOnSQLite(t *testing.T) {
	ctx := context.Background()
	db := postsDB(t, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	count := func(scope nock.TrashScope) int64 {
		t.Helper()
		return must(nock.Count(ctx, db, nock.ApplyTrashScope(nock.Select(posts.ID).From(posts), posts.DeletedAt, scope)))
	}
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	res := must(nock.Exec(ctx, db, nock.SoftDelete(posts, posts.DeletedAt, at).Where(posts.ID.In(1, 2))))
	if n, _ := res.RowsAffected(); n != 2 {
		t.Fatalf("SoftDelete affected %d rows, want 2", n)
	}
	if a, w, o := count(nock.ActiveOnly), count(nock.WithTrashed), count(nock.OnlyTrashed); a != 23 || w != 25 || o != 2 {
		t.Fatalf("active/with/only = %d/%d/%d, want 23/25/2", a, w, o)
	}
	res = must(nock.Exec(ctx, db, nock.SoftDelete(posts, posts.DeletedAt, at.Add(time.Hour)).Where(posts.ID.Eq(1))))
	if n, _ := res.RowsAffected(); n != 0 {
		t.Fatalf("SoftDelete of a trashed row affected %d rows", n)
	}
	got := must(nock.Scalar[time.Time](ctx, db, nock.Select(posts.DeletedAt).From(posts).Where(posts.ID.Eq(1))))
	if !got.Equal(at) {
		t.Fatalf("deleted_at = %v, want the first deletion %v", got, at)
	}

	if _, err := nock.Exec(ctx, db, nock.Insert(posts).Values(posts.ID.Set(100), posts.Author.Set("cy"), posts.Title.Set("again"),
		posts.Slug.Set("slug-a"), posts.CreatedAt.Set(at))); err != nil {
		t.Fatalf("a live row reusing a trashed row's slug: %v", err)
	}
	if _, err := nock.Exec(ctx, db, nock.Restore(posts, posts.DeletedAt).Where(posts.ID.Eq(1))); !errors.Is(err, nock.ErrUniqueViolation) {
		t.Fatalf("restoring over a live slug: err = %v, want ErrUniqueViolation", err)
	}
	res = must(nock.Exec(ctx, db, nock.Restore(posts, posts.DeletedAt).Where(posts.ID.In(2, 3))))
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("Restore affected %d rows, want only the trashed one", n)
	}
	must(nock.Exec(ctx, db, nock.ForceDelete(posts).Where(posts.ID.Eq(1))))
	if a, w, o := count(nock.ActiveOnly), count(nock.WithTrashed), count(nock.OnlyTrashed); a != 25 || w != 25 || o != 0 {
		t.Fatalf("after restore and force delete: active/with/only = %d/%d/%d, want 25/25/0", a, w, o)
	}
}
