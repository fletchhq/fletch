package main

import (
	"go/format"
	"os"
	"strings"
	"testing"
)

func TestMakeDomainsModule(t *testing.T) {
	newScaffoldApp(t)

	r := mustMake(t, "module", "domains")
	if hints := strings.Join(r.Hints, "\n"); !strings.Contains(hints, "go.mod now requires github.com/fletchhq/domains and github.com/fletchhq/sight; run go mod tidy to fetch it, then fletch ax sync") {
		t.Errorf("no go mod tidy hint: %v", r.Hints)
	}
	tidyScaffold(t, ".")
	if out, errOut, code := runCLI(t, "ax", "sync"); code != 0 || !strings.Contains(out, "wrote .agents/skills/domains/SKILL.md") || !strings.Contains(out, "wrote .agents/skills/sight/SKILL.md") {
		t.Fatalf("ax sync after make module domains: exit %d %s %s", code, out, errOut)
	}
	for _, want := range []string{"module.go", "routes.go", "service.go", "store.go", "schema/schema.go", "jobs.go", "events.go", "policy.go", "module_test.go", "admin_domains.go", "admin_domains_test.go", "admin.go"} {
		if !contains(r.Files, "modules/domains/"+want) {
			t.Errorf("make module domains did not write %s: %v", want, r.Files)
		}
	}
	if contains(r.Files, "modules/domains/views/index.crest") {
		t.Errorf("make module domains wrote the generic views: %v", r.Files)
	}
	if !fileExists("modules/domains/schema/schema_gen.go") {
		t.Error("make module domains did not run fletch gen")
	}
	gomod, _ := os.ReadFile("go.mod")
	for _, want := range []string{"github.com/fletchhq/domains v", "github.com/fletchhq/sight v", "github.com/fletchhq/fletch/auth/rbac v"} {
		if !strings.Contains(string(gomod), want) {
			t.Errorf("go.mod lacks %s:\n%s", want, gomod)
		}
	}
	app, _ := os.ReadFile("bootstrap/app.go")
	if !strings.Contains(string(app), `"example.com/demo/modules/domains"`) || !strings.Contains(string(app), "domains.New(db),") || !strings.Contains(string(app), "mountAdmin(app)") {
		t.Errorf("bootstrap/app.go does not mount the module and the panel:\n%s", app)
	}
	if adm, _ := os.ReadFile("bootstrap/admin.go"); !strings.Contains(string(adm), "domains.AdminResources()...") {
		t.Errorf("bootstrap/admin.go:\n%s", adm)
	}
	if hints := strings.Join(r.Hints, "\n"); !strings.Contains(hints, "fletch db generate create_domains") || !strings.Contains(hints, "DOMAINS_ASK_TOKEN") {
		t.Errorf("hints = %v", r.Hints)
	}

	if out, errOut, code := runCLI(t, "make", "module", "domains"); code == 0 || !strings.Contains(out+errOut, "exists") {
		t.Errorf("make module domains twice: exit %d %s %s", code, out, errOut)
	}
	if r := mustMake(t, "job", "domains", "tidy_tokens"); !contains(r.Updated, "modules/domains/jobs.go") {
		t.Errorf("make job into the domains module = %+v", r)
	}

	if out := goIn(t, ".", "vet", "./..."); out != "" {
		t.Logf("vet: %s", out)
	}
	for _, f := range []string{"module.go", "routes.go", "service.go", "store.go", "jobs.go", "events.go", "admin_domains.go", "module_test.go", "admin_domains_test.go"} {
		src, _ := os.ReadFile("modules/domains/" + f)
		if got, err := format.Source(src); err != nil || string(got) != string(src) {
			t.Errorf("%s is not gofmt-clean: %v", f, err)
		}
	}
	if out := goIn(t, ".", "test", "-count=1", "./modules/domains/..."); !strings.Contains(out, "ok  \texample.com/demo/modules/domains") {
		t.Fatalf("generated domains tests did not pass before a migration exists:\n%s", out)
	}

	if out, _, code := runCLI(t, "db", "generate", "create_domains", "--non-interactive"); code != 0 || !strings.Contains(out, "create_domains.sql") {
		t.Fatalf("db generate: exit %d %q", code, out)
	}
	if out, errOut, code := runCLI(t, "check", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("check after db generate: exit %d %s %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "db", "migrate"); code != 0 || !strings.Contains(out, "create_domains") {
		t.Fatalf("db migrate: exit %d %q %s", code, out, errOut)
	}
	if out := goIn(t, ".", "test", "-count=1", "./..."); !strings.Contains(out, "ok  \texample.com/demo/modules/domains") || strings.Contains(out, "FAIL") {
		t.Fatalf("app tests after migrate:\n%s", out)
	}
}
