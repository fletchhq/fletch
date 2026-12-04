package admin_test

import (
	"strings"
	"testing"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/nock/diff"
)

func TestMemoryState(t *testing.T) {
	admintest.StateStoreSuite(t, func(*testing.T) admin.StateStore { return admin.MemoryState() })
}

func TestTablesGenerateMigrations(t *testing.T) {
	var next diff.Schema
	for _, td := range admin.Tables {
		next.Tables = append(next.Tables, td.Spec())
	}
	if err := next.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []diff.Dialect{diff.SQLite, diff.Postgres} {
		res, err := diff.Generate(&diff.Schema{}, &next, diff.Options{Dialect: d})
		if err != nil {
			t.Fatalf("%s: %v", d, err)
		}
		for _, table := range []string{"admin_saved_views", "admin_column_prefs", "admin_runs", "admin_uploads"} {
			if !strings.Contains(res.Up, table) {
				t.Errorf("%s migration lacks %s:\n%s", d, table, res.Up)
			}
		}
	}
}

func TestPanelStateDefaultsToMemory(t *testing.T) {
	w := newWorld(t)
	w.panel.Handler()
	if w.panel.State() == nil {
		t.Fatal("panel has no StateStore")
	}
	custom := admin.MemoryState()
	w = newWorld(t, admin.WithState(custom))
	w.panel.Handler()
	if w.panel.State() != custom {
		t.Fatal("WithState was ignored")
	}
}
