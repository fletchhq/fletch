package data_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fletchhq/fletch/examples/taskflow/app/data"
	taskdb "github.com/fletchhq/fletch/examples/taskflow/db"
	"github.com/fletchhq/fletch/testkit"
)

func TestQueries(t *testing.T) {
	ctx := context.Background()
	tk := testkit.New(t, testkit.WithMigrations(taskdb.Migrations()))
	db := tk.DB.DB
	if _, err := db.Exec(`INSERT INTO users (id, email, handle) VALUES (1, 'ada@example.com', 'ada');
		INSERT INTO boards (id, owner_id, name) VALUES (1, 1, 'B')`); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	a, err := data.QuickAdd(ctx, db, 1, "First @ada due:tomorrow", now)
	if err != nil || a.Assignee != "ada" || a.DueOn != "2026-12-04" || a.Position != 1 {
		t.Fatalf("QuickAdd = %+v, %v", a, err)
	}
	b, err := data.QuickAdd(ctx, db, 1, "Second @nobody due:someday", now)
	if err != nil || b.AssigneeID != 0 || b.DueOn != "" || b.Position != 2 {
		t.Fatalf("QuickAdd with an unknown handle and date = %+v, %v", b, err)
	}
	if _, err := data.QuickAdd(ctx, db, 1, "#only #tags", now); !errors.Is(err, data.ErrEmptyTitle) {
		t.Errorf("a line without a title: %v", err)
	}

	got, err := data.ToggleTask(ctx, db, a.ID)
	if err != nil || !got.Done || got.Seq != 1 {
		t.Fatalf("ToggleTask = %+v, %v", got, err)
	}
	for status, want := range map[string]int{"": 2, "open": 1, "done": 1} {
		tasks, err := data.TasksForBoard(ctx, db, 1, status)
		if err != nil || len(tasks) != want {
			t.Errorf("TasksForBoard(%q) = %d tasks, %v; want %d", status, len(tasks), err, want)
		}
	}
	if _, err := data.TasksForBoard(ctx, db, 1, "all"); !errors.Is(err, data.ErrBadStatus) {
		t.Errorf("a bad status: %v", err)
	}
	if _, err := data.ToggleTask(ctx, db, 99); !errors.Is(err, data.ErrNotFound) {
		t.Errorf("toggling a missing task: %v", err)
	}
	if _, err := data.FindBoard(ctx, db, 99); !errors.Is(err, data.ErrNotFound) {
		t.Errorf("a missing board: %v", err)
	}
	if ds, err := data.UsersForDigest(ctx, db); err != nil || len(ds) != 0 {
		t.Errorf("the only assigned task is done, yet UsersForDigest = %+v, %v", ds, err)
	}
}
