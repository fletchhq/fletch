package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func newScaffoldApp(t *testing.T) string {
	t.Helper()
	root := scaffoldRoot(t)
	dir := t.TempDir() + "/demo"
	if out, errOut, code := runCLI(t, "new", "demo", "--dir", dir, "--module", "example.com/demo", "--fletch-path", root); code != 0 {
		t.Fatalf("new: exit %d %s %s", code, out, errOut)
	}
	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=readonly")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("APP_ENV", "")
	return dir
}

func mustMake(t *testing.T, args ...string) makeResult {
	t.Helper()
	out, errOut, code := runCLI(t, append([]string{"make"}, append(args, "--json")...)...)
	if code != 0 {
		t.Fatalf("make %v: exit %d %s %s", args, code, out, errOut)
	}
	var r makeResult
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("make %v --json: %v\n%s", args, err, out)
	}
	return r
}

func TestMakeGeneratesCompilingParts(t *testing.T) {
	newScaffoldApp(t)

	r := mustMake(t, "module", "posts")
	for _, want := range []string{"module.go", "routes.go", "handlers.go", "service.go", "schema/schema.go", "store.go", "views/index.crest", "jobs.go", "events.go", "policy.go", "module_test.go"} {
		if !contains(r.Files, "modules/posts/"+want) {
			t.Errorf("make module did not write %s: %v", want, r.Files)
		}
	}
	for _, generated := range []string{"modules/posts/schema/schema_gen.go", "modules/posts/views/index_crest.go"} {
		if !fileExists(generated) {
			t.Errorf("make module did not generate %s", generated)
		}
	}
	if b, _ := os.ReadFile("bootstrap/app.go"); !strings.Contains(string(b), `"example.com/demo/modules/posts"`) || !strings.Contains(string(b), "posts.New(db),") {
		t.Errorf("make module did not mount the module:\n%s", b)
	}
	if len(r.Hints) == 0 || !strings.Contains(strings.Join(r.Hints, "\n"), "fletch gen, then fletch db generate") || !contains(r.Updated, "bootstrap/app.go") {
		t.Errorf("hints = %v", r.Hints)
	}

	if b, _ := os.ReadFile("modules/posts/handlers.go"); !strings.Contains(string(b), `"example.com/demo/ui/layouts"`) {
		t.Errorf("make module's handler does not import ui/layouts:\n%s", b)
	}

	if r := mustMake(t, "handler", "posts", "ping_pong"); !contains(r.Files, "modules/posts/handler_ping_pong.go") || len(r.Hints) != 0 {
		t.Errorf("make handler = %+v", r)
	}
	mustMake(t, "live", "posts", "counter")
	if !fileExists("modules/posts/counter.crest") || !fileExists("modules/posts/counter_crest.go") {
		t.Error("make live did not write and compile its template")
	}
	mustMake(t, "job", "posts", "send_digest")
	if got := mustMake(t, "command", "greet_user"); !contains(got.Files, "commands/greet_user.go") || !contains(got.Files, "commands/commands_gen.go") {
		t.Errorf("make command = %+v", got)
	}
	if r := mustMake(t, "handler", "posts", "submit", "--method", "post", "--path", "/posts/{id}/submit"); !contains(r.Updated, "modules/posts/routes.go") {
		t.Errorf("make handler --method = %+v", r)
	}
	if r := mustMake(t, "job", "posts", "tidy"); !contains(r.Updated, "modules/posts/jobs.go") {
		t.Errorf("make job updated = %+v", r.Updated)
	}
	mustMake(t, "policy", "posts", "admin")
	if r := mustMake(t, "policy", "posts", "owner"); len(r.Files) != 0 || !contains(r.Updated, "modules/posts/policy.go") {
		t.Errorf("make policy on an existing policy.go = %+v", r)
	}
	mig := mustMake(t, "migration", "add_extension", "--sql")
	if len(mig.Files) != 1 || !strings.HasPrefix(mig.Files[0], "database/migrations/") || !strings.HasSuffix(mig.Files[0], "_add_extension.sql") {
		t.Errorf("make migration = %+v", mig)
	}
	mustMake(t, "seeder", "demo_data")

	routes, _ := os.ReadFile("modules/posts/routes.go")
	for _, want := range []string{`"/posts/ping-pong"`, `http.MethodPost, "/posts/{id}/submit"`, `fletch.MountLive(a.Router(), "posts.counter", "/posts/counter"`, `"github.com/fletchhq/fletch/live"`} {
		if !strings.Contains(string(routes), want) {
			t.Errorf("routes.go lacks %s:\n%s", want, routes)
		}
	}
	if jobs, _ := os.ReadFile("modules/posts/jobs.go"); !strings.Contains(string(jobs), "quiver.Handle(a.Quiver(), m.runSendDigest)") || !strings.Contains(string(jobs), `"github.com/fletchhq/fletch/quiver"`) {
		t.Errorf("jobs.go:\n%s", jobs)
	}
	job, _ := os.ReadFile("modules/posts/job_send_digest.go")
	for _, want := range []string{"func (SendDigestArgs) Defaults() quiver.JobDefaults", "Queue:       quiver.DefaultQueue", "Priority:    2", "MaxAttempts: 5", "Timeout:     time.Minute", "job *quiver.Job[SendDigestArgs]"} {
		if !strings.Contains(string(job), want) {
			t.Errorf("job_send_digest.go lacks %q:\n%s", want, job)
		}
	}
	pol, _ := os.ReadFile("modules/posts/policy.go")
	for _, want := range []string{"type Policy struct", "type AdminPolicy struct", "type OwnerPolicy struct"} {
		if !strings.Contains(string(pol), want) {
			t.Errorf("policy.go lacks %q", want)
		}
	}
	if out := goIn(t, ".", "vet", "./..."); out != "" {
		t.Logf("vet: %s", out)
	}
	if out := goIn(t, ".", "test", "-count=1", "./..."); !strings.Contains(out, "ok  \texample.com/demo/modules/posts") {
		t.Fatalf("generated module tests did not run:\n%s", out)
	}
	if out, errOut, code := runCLI(t, "check", "--json"); code != 0 || !strings.Contains(out, codeSchemaDrift) || strings.Contains(out, codeUnmounted) || strings.Contains(out, codeModuleBoundary) {
		t.Fatalf("check after make: exit %d %s %s", code, out, errOut)
	}
	if out, _, code := runCLI(t, "db", "generate", "create_posts", "--non-interactive"); code != 0 || !strings.Contains(out, "create_posts.sql") {
		t.Fatalf("db generate: exit %d %q", code, out)
	}
	if out, errOut, code := runCLI(t, "check", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("check after db generate: exit %d %s %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "db", "migrate"); code != 0 || strings.Count(out, "applied") != 3 {
		t.Fatalf("db migrate: exit %d %q %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "hello", "--name", "Ada"); code != 0 || out != "Hello, Ada!\n" {
		t.Fatalf("app command: exit %d %q %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "greet-user"); code != 0 || out != "greet-user\n" {
		t.Fatalf("generated command: exit %d %q %s", code, out, errOut)
	}
}

func TestLayoutsDirPrefersUILayouts(t *testing.T) {
	t.Chdir(t.TempDir())
	if got := layoutsDir(); got != "ui/layouts" {
		t.Errorf("new app: layoutsDir = %q", got)
	}
	if err := os.Mkdir("layouts", 0o755); err != nil {
		t.Fatal(err)
	}
	if got := layoutsDir(); got != "layouts" {
		t.Errorf("app with only a top-level layouts/: layoutsDir = %q", got)
	}
	if err := os.MkdirAll("ui/layouts", 0o755); err != nil {
		t.Fatal(err)
	}
	if got := layoutsDir(); got != "ui/layouts" {
		t.Errorf("app with both: layoutsDir = %q", got)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestMakeRefusals(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, _, code := runCLI(t, "make"); code != 2 {
		t.Errorf("make alone: exit %d", code)
	}
	if _, _, code := runCLI(t, "make", "gizmo", "x"); code != 2 {
		t.Errorf("unknown kind: exit %d", code)
	}
	if _, _, code := runCLI(t, "make", "handler", "onlyone"); code != 2 {
		t.Errorf("handler with one name: exit %d", code)
	}
	for _, bad := range []string{"Posts", "my-mod", "1x", "a b"} {
		if _, _, code := runCLI(t, "make", "module", bad); code != 2 {
			t.Errorf("module %q: exit %d, want 2", bad, code)
		}
	}
	if _, errOut, code := runCLI(t, "make", "module", "posts"); code != 1 || !strings.Contains(errOut, "go.mod") {
		t.Errorf("outside an app: exit %d %s", code, errOut)
	}
	writeFiles(t, map[string]string{"go.mod": "module example.com/x\n\ngo 1.27\n"})
	if _, errOut, code := runCLI(t, "make", "handler", "nomod", "x"); code != 1 || !strings.Contains(errOut, `no module "nomod"`) {
		t.Errorf("handler in a missing module: exit %d %s", code, errOut)
	}
	if _, errOut, code := runCLI(t, "make", "seeder", "x"); code != 1 || !strings.Contains(errOut, "database/seeders") {
		t.Errorf("seeder without the package: exit %d %s", code, errOut)
	}
	writeFiles(t, map[string]string{"commands/hi.go": "package commands\n"})
	if _, errOut, code := runCLI(t, "make", "command", "hi"); code != 1 || !strings.Contains(errOut, "--force") {
		t.Errorf("existing file: exit %d %s", code, errOut)
	}
}

func TestMakeJSONErrors(t *testing.T) {
	newScaffoldApp(t)
	for _, c := range []struct {
		args []string
		code string
		exit int
	}{
		{[]string{"handler", "nope", "x"}, "module_not_found", 1},
		{[]string{"module", "Bad-Name"}, "invalid_name", 2},
		{[]string{"handler", "home", "x", "--method", "FETCH"}, "invalid_method", 2},
		{[]string{"seeder"}, "usage", 2},
	} {
		out, _, exit := runCLI(t, append([]string{"make"}, append(c.args, "--json")...)...)
		var e struct {
			Error makeError `json:"error"`
		}
		if exit != c.exit || json.Unmarshal([]byte(out), &e) != nil || e.Error.Code != c.code || e.Error.Message == "" {
			t.Errorf("make %v --json: exit %d %q", c.args, exit, out)
		}
	}
}

func TestMakeEmail(t *testing.T) {
	newScaffoldApp(t)

	r := mustMake(t, "email", "welcome")
	for _, want := range []string{"ui/emails/layout.go", "ui/emails/layout.crest", "ui/emails/welcome.go", "ui/emails/welcome.crest"} {
		if !contains(r.Files, want) {
			t.Errorf("make email did not write %s: %v", want, r.Files)
		}
	}
	for _, generated := range []string{"ui/emails/layout_crest.go", "ui/emails/welcome_crest.go"} {
		if !fileExists(generated) {
			t.Errorf("make email did not generate %s", generated)
		}
	}
	if h := strings.Join(r.Hints, "\n"); !strings.Contains(h, "fletch gen") || !strings.Contains(h, "mail.RenderHTML(ctx, emails.Welcome{...})") {
		t.Errorf("hints = %v", r.Hints)
	}

	layout, _ := os.ReadFile("ui/emails/layout.crest")
	if err := os.WriteFile("ui/emails/layout.crest", append(layout, []byte("<!-- mine -->\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	r = mustMake(t, "email", "PasswordReset")
	if len(r.Files) != 2 || !contains(r.Files, "ui/emails/password_reset.go") || !contains(r.Files, "ui/emails/password_reset.crest") {
		t.Errorf("second make email = %v", r.Files)
	}
	if b, _ := os.ReadFile("ui/emails/layout.crest"); !strings.Contains(string(b), "<!-- mine -->") {
		t.Error("second make email overwrote layout.crest")
	}
	if b, _ := os.ReadFile("ui/emails/password_reset.go"); !strings.Contains(string(b), "type PasswordReset struct") {
		t.Errorf("password_reset.go:\n%s", b)
	}
	if r := mustMake(t, "email", "order-shipped"); !contains(r.Files, "ui/emails/order_shipped.go") {
		t.Errorf("kebab-case name: %v", r.Files)
	}

	out, _, code := runCLI(t, "make", "email", "welcome", "--json")
	if code == 0 || !strings.Contains(out, `"file_exists"`) {
		t.Errorf("repeat without --force: exit %d %s", code, out)
	}
	if out, _, code := runCLI(t, "make", "email", "layout", "--json"); code == 0 || !strings.Contains(out, `"invalid_name"`) {
		t.Errorf("email layout: exit %d %s", code, out)
	}
	r = mustMake(t, "email", "welcome", "--force")
	if contains(r.Files, "ui/emails/layout.crest") || contains(r.Files, "ui/emails/layout.go") {
		t.Errorf("--force rewrote the layout: %v", r.Files)
	}
	if b, _ := os.ReadFile("ui/emails/layout.crest"); !strings.Contains(string(b), "<!-- mine -->") {
		t.Error("--force overwrote the edited layout")
	}
}

func TestMakeEmailForceKeepsLayout(t *testing.T) {
	newScaffoldApp(t)
	mustMake(t, "email", "welcome_email")
	for f, c := range map[string]string{"ui/emails/layout.go": "", "ui/emails/layout.crest": "<!-- mine -->\n", "ui/emails/welcome_email.crest": "<!-- edited -->\n"} {
		b, _ := os.ReadFile(f)
		if err := os.WriteFile(f, append(b, []byte(c)...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	goBefore, _ := os.ReadFile("ui/emails/layout.go")
	mustMake(t, "email", "welcome_email", "--force")
	if b, _ := os.ReadFile("ui/emails/layout.crest"); !strings.Contains(string(b), "<!-- mine -->") {
		t.Error("layout.crest overwritten")
	}
	if b, _ := os.ReadFile("ui/emails/layout.go"); string(b) != string(goBefore) {
		t.Error("layout.go overwritten")
	}
	if b, _ := os.ReadFile("ui/emails/welcome_email.crest"); strings.Contains(string(b), "<!-- edited -->") {
		t.Error("--force did not overwrite welcome_email.crest")
	}
}

func TestMakeEmailForceRollbackOnCompileError(t *testing.T) {
	newScaffoldApp(t)
	mustMake(t, "email", "welcome_email")
	origGo, _ := os.ReadFile("ui/emails/welcome_email.go")
	origCrest, _ := os.ReadFile("ui/emails/welcome_email.crest")
	customGo := append(origGo, []byte("// keep me\n")...)
	customCrest := append(origCrest, []byte("<!-- keep me -->\n")...)
	if err := os.WriteFile("ui/emails/welcome_email.go", customGo, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("ui/emails/welcome_email.crest", customCrest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("ui/emails/broken_other.crest", []byte("<p>{unterminated</p>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, code := runCLI(t, "make", "email", "welcome_email", "--force", "--json")
	if code == 0 || !strings.Contains(out, `"make_failed"`) {
		t.Fatalf("expected make_failed, got exit %d %s", code, out)
	}
	if got, _ := os.ReadFile("ui/emails/welcome_email.go"); string(got) != string(customGo) {
		t.Errorf("welcome_email.go not restored after failed --force")
	}
	if got, _ := os.ReadFile("ui/emails/welcome_email.crest"); string(got) != string(customCrest) {
		t.Errorf("welcome_email.crest not restored after failed --force")
	}
}

func TestMakeEmailRejectsBadNames(t *testing.T) {
	newScaffoldApp(t)
	for _, name := range []string{"layout_", "Layout", "notice_linux", "notice_arm64", "security_test", "welcome_crest"} {
		out, _, code := runCLI(t, "make", "email", name, "--json")
		if code == 0 || !strings.Contains(out, `"invalid_name"`) {
			t.Errorf("%s: exit %d %s", name, code, out)
		}
	}
	if fileExists("ui/emails") {
		entries, _ := os.ReadDir("ui/emails")
		t.Errorf("rejected names left files: %v", entries)
	}
	mustMake(t, "email", "welcome_email")
	out, _, code := runCLI(t, "make", "email", "welcome__email", "--json")
	if code == 0 || !strings.Contains(out, `"file_exists"`) {
		t.Errorf("welcome__email: exit %d %s", code, out)
	}
	entries, _ := os.ReadDir("ui/emails")
	for _, e := range entries {
		if strings.Contains(e.Name(), "__") {
			t.Errorf("stray file %s", e.Name())
		}
	}
}

func TestMakeEmailRendersAndChecks(t *testing.T) {
	dir := newScaffoldApp(t)
	mustMake(t, "email", "welcome")
	if out, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("gen: exit %d %s %s", code, out, errOut)
	}
	if err := os.MkdirAll("mailer", 0o755); err != nil {
		t.Fatal(err)
	}
	src := `package mailer

import (
	"context"
	"strings"
	"testing"

	"example.com/demo/ui/emails"
	"github.com/fletchhq/fletch/mail"
)

func TestWelcome(t *testing.T) {
	html, err := mail.RenderHTML(context.Background(), emails.Welcome{Subject: "Hi there", Name: "Ada"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"max-width:600px", "<h1", "Hi there", "Hello, Ada."} {
		if !strings.Contains(html, want) {
			t.Errorf("html lacks %q:\n%s", want, html)
		}
	}
	m := mail.Message{From: "a@example.com", To: []string{"b@example.com"}, HTML: html}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
}
`
	if err := os.WriteFile("mailer/mailer_test.go", []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := goIn(t, dir, "test", "-count=1", "./mailer/..."); !strings.Contains(out, "ok  \texample.com/demo/mailer") {
		t.Fatalf("mailer test did not pass:\n%s", out)
	}
	if out, errOut, code := runCLI(t, "check", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("check: exit %d %s %s", code, out, errOut)
	}
}
