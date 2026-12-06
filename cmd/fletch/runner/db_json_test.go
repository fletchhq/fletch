package runner

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDBStatusNamesTheDatabase(t *testing.T) {
	dbProject(t)
	runGenerate(t, "create_accounts")
	out, errOut, code := runCLI(t, "db", "status")
	if code != 0 || !strings.HasPrefix(out, "database: storage/app.db (default)\n") {
		t.Fatalf("exit %d %q %s", code, out, errOut)
	}
	t.Setenv("DATABASE_URL", "sqlite:other.db")
	out, _, _ = runCLI(t, "db", "status", "--json")
	var st struct {
		Database string `json:"database"`
		Source   string `json:"database_source"`
	}
	if json.Unmarshal([]byte(out), &st) != nil || st.Database != "other.db" || st.Source != "$DATABASE_URL" {
		t.Fatalf("status --json: %s", out)
	}
	if got := dbTarget("postgres://app:hunter2@db:5432/app"); strings.Contains(got, "hunter2") || !strings.Contains(got, "db:5432/app") {
		t.Errorf("dbTarget leaks the password: %s", got)
	}
}

func TestDBJSONErrors(t *testing.T) {
	dbProject(t)
	out, errOut, code := runCLI(t, "db", "migrate", "--json")
	if e := jsonError(t, out); code != 1 || errOut != "" || e.Code != "no_migrations" || !strings.Contains(e.Hint, "fletch db generate") {
		t.Fatalf("no migrations: exit %d %+v %q", code, e, errOut)
	}
	if _, errOut, code := runCLI(t, "db", "migrate"); code != 1 || !strings.Contains(errOut, "fletch db migrate: no database/migrations directory") {
		t.Fatalf("text: exit %d %q", code, errOut)
	}
	out, _, code = runCLI(t, "db", "status", "--json", "--bogus")
	if e := jsonError(t, out); code != 2 || e.Code != "bad_arguments" {
		t.Fatalf("usage: exit %d %+v", code, e)
	}
	runGenerate(t, "create_accounts")
	out, _, code = runCLI(t, "db", "status", "--json", "--dsn", "postgres://app:hunter2@127.0.0.1:1/app")
	if e := jsonError(t, out); code != 1 || e.Code == "" || strings.Contains(out, "hunter2") {
		t.Fatalf("open failure: exit %d %s", code, out)
	}
}
