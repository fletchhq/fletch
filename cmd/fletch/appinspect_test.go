package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

func axInspectCLI(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = runAxInspect(t.Context(), args, &out, &errOut)
	return out.String(), errOut.String(), code
}

func TestRunAxInspectUnknownSectionIsConcise(t *testing.T) {
	t.Chdir(t.TempDir())
	_, errOut, code := axInspectCLI(t, "bogus")
	if code != 2 || !strings.Contains(errOut, `unknown section "bogus"`) || !strings.Contains(errOut, "valid sections: all, subsystems, routes, live") ||
		strings.Contains(errOut, "usage:") || strings.Count(errOut, "\n") != 1 {
		t.Fatalf("exit %d:\n%s", code, errOut)
	}

	out, errOut, code := axInspectCLI(t, "bogus", "--json")
	var e struct {
		Error ax.ToolError `json:"error"`
	}
	if code != 2 || errOut != "" || json.Unmarshal([]byte(out), &e) != nil || e.Error.Code != "bad_arguments" || !strings.Contains(e.Error.Hint, "pubsub") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
}

const inspectAppMain = `package main

import (
	"context"
	"net/http"
	"os"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
)

type ping struct{}

func (ping) Kind() string { return "ping" }

func main() {
	app := fletch.New(fletch.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/hello", http.NotFoundHandler(), router.WithName("hello"))
	}))
	quiver.Handle(app.Quiver(), func(context.Context, *quiver.Job[ping]) error { return nil })
	pubsub.Subscribe(context.Background(), app.PubSub(), pubsub.NewTopic[string]("orders.created"), func(context.Context, *pubsub.Message[string]) error { return nil })
	if app.HandleInspectFlag(os.Args[1:], os.Stdout) {
		return
	}
	http.ListenAndServe(os.Getenv("FLETCH_ADDR"), app.Handler())
}
`

func TestRunAxInspectEverySection(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": inspectAppMain})

	out, errOut, code := axInspectCLI(t, "routes")
	if code != 0 || !strings.Contains(out, "/hello") || strings.HasPrefix(strings.TrimSpace(out), "[") {
		t.Fatalf("routes text: exit %d %s\n%s", code, errOut, out)
	}
	out, _, _ = axInspectCLI(t, "routes", "--json")
	var routes []ax.RouteInfo
	if json.Unmarshal([]byte(out), &routes) != nil || !slices.ContainsFunc(routes, func(r ax.RouteInfo) bool { return r.Name == "hello" }) {
		t.Fatalf("routes json:\n%s", out)
	}

	out, _, code = axInspectCLI(t, "jobs", "--json")
	var jobs ax.JobsInspect
	if code != 0 || json.Unmarshal([]byte(out), &jobs) != nil || jobs.Provider != "quiver.memory" || !slices.Equal(jobs.Kinds, []string{"ping"}) {
		t.Fatalf("jobs: %s", out)
	}
	if out, _, _ = axInspectCLI(t, "jobs"); !strings.Contains(out, "kinds: ping") {
		t.Errorf("jobs text:\n%s", out)
	}

	out, _, code = axInspectCLI(t, "pubsub", "--json")
	var ps ax.PubSubInspect
	if code != 0 || json.Unmarshal([]byte(out), &ps) != nil || !slices.Contains(ps.Topics, "orders.created") {
		t.Fatalf("pubsub: %s", out)
	}

	for _, section := range []string{"live", "components", "subsystems", "config", "commands", "storage", "assets", "images", "elements"} {
		out, errOut, code := axInspectCLI(t, section, "--json")
		if code != 0 || !json.Valid([]byte(out)) {
			t.Errorf("%s --json: exit %d %s\n%s", section, code, errOut, out)
		}
		if out, _, code := axInspectCLI(t, section); code != 0 || json.Valid([]byte(out)) && strings.TrimSpace(out) != "" {
			t.Errorf("%s printed JSON without --json:\n%s", section, out)
		}
	}

	first, _, code := axInspectCLI(t, "--json")
	var all map[string]json.RawMessage
	if code != 0 || json.Unmarshal([]byte(first), &all) != nil {
		t.Fatalf("overview: %s", first)
	}
	for _, key := range []string{"subsystems", "routes", "live", "jobs", "pubsub", "storage", "config", "modules", "schema"} {
		if _, ok := all[key]; !ok {
			t.Errorf("overview has no %s", key)
		}
	}
	if again, _, _ := axInspectCLI(t, "all", "--json"); again != first {
		t.Errorf("overview is not deterministic:\n%s\n---\n%s", first, again)
	}
	if text, _, _ := axInspectCLI(t); json.Valid([]byte(text)) || !strings.Contains(text, "jobs: ping") || !strings.Contains(text, "pubsub topics: orders.created") {
		t.Errorf("overview text:\n%s", text)
	}
}

func TestInspectModulesFindsJobsTopicsAndPolicies(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"modules/billing/module.go": "package billing\n",
		"modules/billing/jobs.go": `package billing

type ChargeArgs struct{}

func (ChargeArgs) Kind() string { return "billing.charge" }

func (ChargeArgs) Other() string { return "not a job" }
`,
		"modules/billing/events.go": `package billing

import "github.com/fletchhq/fletch/pubsub"

var Paid = pubsub.NewTopic[struct{}]("billing.paid")
`,
		"modules/billing/policy.go": `package billing

type InvoicePolicy struct{}

type helperPolicy struct{}
`,
		"modules/billing/jobs_test.go": `package billing

type FakeArgs struct{}

func (FakeArgs) Kind() string { return "test.only" }
`,
	}
	for name, src := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mods, err := inspectModules(dir)
	if err != nil || len(mods) != 1 {
		t.Fatalf("modules = %+v %v", mods, err)
	}
	m := mods[0]
	if !slices.Equal(m.Jobs, []string{"billing.charge"}) || !slices.Equal(m.Topics, []string{"billing.paid"}) || !slices.Equal(m.Policies, []string{"InvoicePolicy"}) {
		t.Errorf("billing = jobs %v topics %v policies %v", m.Jobs, m.Topics, m.Policies)
	}
}
