package admintest

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/admin"
)

// StateStoreSuite checks a StateStore against the contract admin relies on.
// newStore returns an empty store for each subtest.
func StateStoreSuite(t *testing.T, newStore func(t *testing.T) admin.StateStore) {
	t.Helper()

	ctx := context.Background()

	t.Run("saved views", func(t *testing.T) {
		s := newStore(t)
		must(t, s.SaveView(ctx, admin.SavedView{ID: "v1", Panel: "admin", Resource: "orders", Subject: "ada", Name: "Unpaid", Query: "f.status=paid", Columns: []string{"number", "total"}}))
		must(t, s.SaveView(ctx, admin.SavedView{ID: "v2", Panel: "admin", Resource: "orders", Subject: "bob", Name: "Big", Query: "sort=-total", Shared: true}))
		must(t, s.SaveView(ctx, admin.SavedView{ID: "v3", Panel: "admin", Resource: "orders", Subject: "bob", Name: "Mine"}))
		must(t, s.SaveView(ctx, admin.SavedView{ID: "v4", Panel: "partners", Resource: "orders", Subject: "ada", Name: "Other panel"}))
		got, err := s.SavedViews(ctx, "admin", "orders", "ada")
		must(t, err)
		if ids := viewIDs(got); !slices.Equal(ids, []string{"v2", "v1"}) {
			t.Fatalf("ada sees %v, want [v2 v1] (shared Big, own Unpaid, by name)", ids)
		}
		if v := got[1]; v.Query != "f.status=paid" || !slices.Equal(v.Columns, []string{"number", "total"}) || v.CreatedAt.IsZero() {
			t.Fatalf("view read back as %+v", v)
		}
		must(t, s.SaveView(ctx, admin.SavedView{ID: "v1", Panel: "admin", Resource: "orders", Subject: "ada", Name: "Unpaid", Query: "f.status=unpaid"}))
		got, _ = s.SavedViews(ctx, "admin", "orders", "ada")
		if got[1].Query != "f.status=unpaid" || len(got[1].Columns) != 0 {
			t.Fatalf("SaveView did not replace v1: %+v", got[1])
		}
		must(t, s.DeleteView(ctx, "v1"))
		if err := s.DeleteView(ctx, "v1"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("deleting a missing view: %v", err)
		}
		if err := s.SaveView(ctx, admin.SavedView{Name: "no id"}); err == nil {
			t.Fatal("SaveView accepted a view with no ID")
		}
	})

	t.Run("columns", func(t *testing.T) {
		s := newStore(t)
		cols, err := s.Columns(ctx, "admin", "orders", "ada")
		must(t, err)
		if cols != nil {
			t.Fatalf("columns before any choice = %v, want nil", cols)
		}
		must(t, s.SetColumns(ctx, "admin", "orders", "ada", []string{"number", "total"}))
		must(t, s.SetColumns(ctx, "admin", "orders", "ada", []string{"total"}))
		must(t, s.SetColumns(ctx, "admin", "orders", "bob", []string{"number"}))
		cols, _ = s.Columns(ctx, "admin", "orders", "ada")
		if !slices.Equal(cols, []string{"total"}) {
			t.Fatalf("columns = %v, want [total]", cols)
		}
		must(t, s.SetColumns(ctx, "admin", "orders", "ada", nil))
		cols, _ = s.Columns(ctx, "admin", "orders", "ada")
		if cols == nil || len(cols) != 0 {
			t.Fatalf("columns after choosing none = %#v, want empty and not nil", cols)
		}
	})

	t.Run("runs", func(t *testing.T) {
		s := newStore(t)
		r, created, err := s.BeginRun(ctx, admin.RunRecord{ID: "run_1", Panel: "admin", Resource: "orders", Action: "refund", Subject: "ada", RunProgress: admin.RunProgress{Total: 3}})
		must(t, err)
		if !created || r.State != admin.RunQueued || r.CreatedAt.IsZero() {
			t.Fatalf("BeginRun = %+v, %v", r, created)
		}
		again, created, err := s.BeginRun(ctx, admin.RunRecord{ID: "run_1", Panel: "admin", Action: "other"})
		must(t, err)
		if created || again.Action != "refund" || again.Total != 3 {
			t.Fatalf("second BeginRun with the same ID = %+v, %v; want the first run", again, created)
		}
		time.Sleep(2 * time.Millisecond)
		must(t, s.UpdateRun(ctx, "run_1", admin.RunUpdate{State: admin.RunRunning, Progress: &admin.RunProgress{Done: 1, Total: 3, Note: "1 of 3"}}))
		must(t, s.UpdateRun(ctx, "run_1", admin.RunUpdate{Progress: &admin.RunProgress{Done: 1, Total: 3, Note: "1 of 3"}}))
		must(t, s.UpdateRun(ctx, "run_1", admin.RunUpdate{State: admin.RunSucceeded, Result: "Refunded 3 orders"}))
		got, err := s.Run(ctx, "run_1")
		must(t, err)
		if got.State != admin.RunSucceeded || got.Done != 1 || got.Note != "1 of 3" || got.Result != "Refunded 3 orders" || !got.UpdatedAt.After(got.CreatedAt) {
			t.Fatalf("run = %+v", got)
		}
		if _, err := s.Run(ctx, "nope"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("Run(nope): %v", err)
		}
		if err := s.UpdateRun(ctx, "nope", admin.RunUpdate{}); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("UpdateRun(nope): %v", err)
		}
		if _, _, err := s.BeginRun(ctx, admin.RunRecord{ID: "run_2"}); err == nil {
			t.Fatal("BeginRun accepted a run with no panel or action")
		}
	})

	t.Run("uploads", func(t *testing.T) {
		s := newStore(t)
		u := s.Uploads()
		old := time.Now().Add(-48 * time.Hour).UTC()
		must(t, u.Begin(ctx, admin.UploadRecord{Key: "a", Panel: "admin", Resource: "products", Field: "image", Subject: "ada", ContentType: "image/png", Size: 10, CreatedAt: old}))
		must(t, u.Begin(ctx, admin.UploadRecord{Key: "b", Panel: "admin", Resource: "products", Field: "image", Subject: "ada", CreatedAt: old}))
		must(t, u.Begin(ctx, admin.UploadRecord{Key: "c", Panel: "admin", Resource: "products", Field: "image", Subject: "ada"}))
		if err := u.Begin(ctx, admin.UploadRecord{Key: "a"}); err == nil {
			t.Fatal("Begin accepted a key twice")
		}
		must(t, u.Commit(ctx, "b"))
		if err := u.Commit(ctx, "nope"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("Commit(nope): %v", err)
		}
		got, err := u.Get(ctx, "a")
		must(t, err)
		if got.ContentType != "image/png" || got.Size != 10 || got.Committed || got.Subject != "ada" {
			t.Fatalf("Get(a) = %+v", got)
		}
		swept, err := u.Sweep(ctx, time.Now().Add(-24*time.Hour))
		must(t, err)
		if len(swept) != 1 || swept[0].Key != "a" {
			t.Fatalf("Sweep = %+v, want only the old uncommitted a", swept)
		}
		if _, err := u.Get(ctx, "a"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("swept upload still there: %v", err)
		}
		for _, k := range []string{"b", "c"} {
			if _, err := u.Get(ctx, k); err != nil {
				t.Fatalf("Sweep removed %s: %v", k, err)
			}
		}
	})

	t.Run("upload claims", func(t *testing.T) {
		s := newStore(t)
		u := s.Uploads()
		old := time.Now().Add(-48 * time.Hour).UTC()
		cutoff := time.Now().Add(-24 * time.Hour)
		must(t, u.Begin(ctx, admin.UploadRecord{Key: "x", Panel: "admin", Resource: "products", Field: "image", Subject: "ada", CreatedAt: old}))
		must(t, u.Begin(ctx, admin.UploadRecord{Key: "y", Panel: "admin", Resource: "products", Field: "image", Subject: "ada", CreatedAt: old}))
		must(t, u.Commit(ctx, "y"))
		swept, err := u.Sweep(ctx, cutoff)
		must(t, err)
		if len(swept) != 1 || swept[0].Key != "x" {
			t.Fatalf("Sweep = %+v, want x", swept)
		}
		if err := u.Commit(ctx, "x"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("Commit of a claimed upload: %v, want ErrNotFound", err)
		}
		swept, err = u.Sweep(ctx, cutoff)
		must(t, err)
		if len(swept) != 1 || swept[0].Key != "x" {
			t.Fatalf("a claim not yet forgotten was not swept again: %+v", swept)
		}
		must(t, u.Forget(ctx, "x"))
		if err := u.Forget(ctx, "x"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("Forget twice: %v", err)
		}
		if err := u.Forget(ctx, "y"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("Forget of an unclaimed upload: %v", err)
		}

		must(t, u.Release(ctx, "y"))
		if _, err := u.Get(ctx, "y"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("a released upload still reads: %v", err)
		}
		swept, err = u.Sweep(ctx, time.Now().Add(-72*time.Hour))
		must(t, err)
		if len(swept) != 1 || swept[0].Key != "y" {
			t.Fatalf("a released upload was not swept: %+v", swept)
		}
		must(t, u.Forget(ctx, "y"))
		if err := u.Release(ctx, "nope"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("Release(nope): %v", err)
		}
	})

	t.Run("commit races sweep", func(t *testing.T) {
		s := newStore(t)
		u := s.Uploads()
		old := time.Now().Add(-48 * time.Hour).UTC()
		for i := range 20 {
			key := "race-" + strconv.Itoa(i)
			must(t, u.Begin(ctx, admin.UploadRecord{Key: key, Panel: "admin", Resource: "products", Field: "image", Subject: "ada", CreatedAt: old}))
			var wg sync.WaitGroup
			var commitErr, sweepErr error
			var swept []admin.UploadRecord
			wg.Add(2)
			go func() { defer wg.Done(); commitErr = u.Commit(ctx, key) }()
			go func() { defer wg.Done(); swept, sweepErr = u.Sweep(ctx, time.Now()) }()
			wg.Wait()
			must(t, sweepErr)
			claimed := slices.ContainsFunc(swept, func(r admin.UploadRecord) bool { return r.Key == key })
			if commitErr != nil && !errors.Is(commitErr, admin.ErrNotFound) {
				t.Fatal(commitErr)
			}
			if committed := commitErr == nil; committed == claimed {
				t.Fatalf("%s: committed=%v claimed=%v; exactly one must win", key, committed, claimed)
			}
			if claimed {
				must(t, u.Forget(ctx, key))
			}
		}
	})
}

func viewIDs(vs []admin.SavedView) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.ID
	}
	return out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
