package main

import (
	"encoding/json"
	"go/format"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func goFilesFormatted(t *testing.T, roots ...string) {
	t.Helper()
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_crest.go") {
				return err
			}
			src, _ := os.ReadFile(p)
			if got, ferr := format.Source(src); ferr != nil || string(got) != string(src) {
				t.Errorf("%s is not gofmt-clean: %v", p, ferr)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestMakeAuth(t *testing.T) {
	newScaffoldApp(t)

	r := mustMake(t, "auth")
	for _, want := range []string{
		"modules/auth/module.go", "modules/auth/options.go", "modules/auth/schema.go", "modules/auth/service.go",
		"modules/auth/handlers.go", "modules/auth/module_test.go", "modules/auth/views/views.go",
		"modules/auth/views/register.crest", "modules/auth/views/login.crest", "modules/auth/views/forgot_password.crest",
		"modules/auth/views/reset_password.crest", "modules/auth/views/magic_link.crest", "modules/auth/views/mfa_setup.crest",
		"modules/auth/views/mfa_challenge.crest", "modules/auth/views/mfa_codes.crest", "modules/auth/views/sessions.crest",
		"modules/auth/views/account.crest", "modules/auth/views/message.crest",
		"ui/emails/verify_email.crest", "ui/emails/reset_password.crest", "ui/emails/magic_link.crest", "ui/emails/layout.crest",
	} {
		if !contains(r.Files, want) {
			t.Errorf("make auth did not write %s: %v", want, r.Files)
		}
	}
	for _, absent := range []string{"modules/auth/social.go", "modules/auth/passkeys.go", "resources/js/passkeys.js"} {
		if contains(r.Files, absent) || fileExists(absent) {
			t.Errorf("make auth without flags wrote %s", absent)
		}
	}
	for _, generated := range []string{"modules/auth/schema_gen.go", "modules/auth/views/login_crest.go", "ui/emails/magic_link_crest.go"} {
		if !fileExists(generated) {
			t.Errorf("make auth did not generate %s", generated)
		}
	}
	var migration string
	for _, f := range r.Files {
		if strings.HasPrefix(f, "database/migrations/") && strings.HasSuffix(f, "_create_auth.sql") {
			migration = f
		}
	}
	if migration == "" {
		t.Fatalf("make auth did not write a migration: %v", r.Files)
	}
	sql, _ := os.ReadFile(migration)
	for _, want := range []string{`"users"`, `"auth_recovery_codes"`, `"auth_remember_tokens"`, `"auth_password_resets"`, `"totp_last_step"`, `"deleted_at"`} {
		if !strings.Contains(string(sql), want) {
			t.Errorf("migration lacks %s:\n%s", want, sql)
		}
	}
	if strings.Contains(string(sql), "auth_oauth_identities") || strings.Contains(string(sql), "auth_passkeys") {
		t.Errorf("migration has the optional tables:\n%s", sql)
	}
	app, _ := os.ReadFile("bootstrap/app.go")
	if !strings.Contains(string(app), `"example.com/demo/modules/auth"`) || !strings.Contains(string(app), "auth.New(db),") {
		t.Errorf("bootstrap/app.go does not mount the module:\n%s", app)
	}
	gomod, _ := os.ReadFile("go.mod")
	if !strings.Contains(string(gomod), "github.com/fletchhq/fletch/auth/totp v") || strings.Contains(string(gomod), "auth/oauth v0") || strings.Contains(string(gomod), "auth/passkey v0") {
		t.Errorf("go.mod:\n%s", gomod)
	}
	if hints := strings.Join(r.Hints, "\n"); !strings.Contains(hints, "AUTH_SECRET") {
		t.Errorf("hints = %v", r.Hints)
	}

	goFilesFormatted(t, "modules/auth", "ui/emails")
	if out := goIn(t, ".", "test", "-count=1", "./..."); !strings.Contains(out, "ok  \texample.com/demo/modules/auth") || strings.Contains(out, "FAIL") {
		t.Fatalf("the generated app's tests:\n%s", out)
	}
	if out, errOut, code := runCLI(t, "check", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("check after make auth: exit %d %s %s", code, out, errOut)
	}

	for _, again := range [][]string{{"make", "auth"}, {"make", "auth", "--social"}} {
		if out, errOut, code := runCLI(t, again...); code == 0 || !strings.Contains(out+errOut, "exists") {
			t.Errorf("%v over an existing module: exit %d %s %s", again, code, out, errOut)
		}
	}
	custom := "modules/auth/handlers.go"
	if err := os.WriteFile(custom, []byte("// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := runCLI(t, "make", "auth", "--force"); code != 0 {
		t.Fatalf("make auth --force: exit %d %s", code, errOut)
	}
	if b, _ := os.ReadFile(custom); strings.Contains(string(b), "// edited") {
		t.Error("make auth --force did not overwrite handlers.go")
	}
	if out := goIn(t, ".", "build", "./..."); out != "" {
		t.Logf("build: %s", out)
	}
}

func TestMakeAuthSocialAndPasskeys(t *testing.T) {
	newScaffoldApp(t)

	r := mustMake(t, "auth", "--social", "--passkeys")
	for _, want := range []string{"modules/auth/social.go", "modules/auth/passkeys.go", "resources/js/passkeys.js"} {
		if !contains(r.Files, want) {
			t.Errorf("make auth --social --passkeys did not write %s: %v", want, r.Files)
		}
	}
	var sql []byte
	for _, f := range r.Files {
		if strings.HasSuffix(f, "_create_auth.sql") {
			sql, _ = os.ReadFile(f)
		}
	}
	for _, want := range []string{`"auth_oauth_identities"`, `"auth_passkeys"`} {
		if !strings.Contains(string(sql), want) {
			t.Errorf("migration lacks %s:\n%s", want, sql)
		}
	}
	gomod, _ := os.ReadFile("go.mod")
	for _, want := range []string{"auth/totp v", "auth/oauth v", "auth/passkey v"} {
		if !strings.Contains(string(gomod), want) {
			t.Errorf("go.mod lacks %s:\n%s", want, gomod)
		}
	}
	if login, _ := os.ReadFile("modules/auth/views/login.crest"); !strings.Contains(string(login), "data-passkey-login") || !strings.Contains(string(login), "/auth/oauth/") {
		t.Errorf("the login page does not offer social and passkey sign-in:\n%s", login)
	}

	goFilesFormatted(t, "modules/auth")
	if out := goIn(t, ".", "test", "-race", "-count=1", "./..."); !strings.Contains(out, "ok  \texample.com/demo/modules/auth") || strings.Contains(out, "FAIL") {
		t.Fatalf("the generated app's tests:\n%s", out)
	}
	if out, errOut, code := runCLI(t, "check", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("check after make auth --social --passkeys: exit %d %s %s", code, out, errOut)
	}

	if _, errOut, code := runCLI(t, "make", "auth", "--force"); code != 0 {
		t.Fatalf("make auth --force: exit %d %s", code, errOut)
	}
	for _, gone := range []string{"modules/auth/social.go", "modules/auth/passkeys.go"} {
		if fileExists(gone) {
			t.Errorf("make auth --force without flags left %s", gone)
		}
	}
	goIn(t, ".", "build", "./...")
}

func TestMakeAuthFlagsBeforeSubcommand(t *testing.T) {
	newScaffoldApp(t)
	out, errOut, code := runCLI(t, "make", "--social", "auth", "--json")
	if code != 0 {
		t.Fatalf("make --social auth --json: exit %d %s %s", code, out, errOut)
	}
	if !json.Valid([]byte(out)) {
		t.Fatalf("not valid JSON: %s", out)
	}
	if !fileExists("modules/auth/social.go") {
		t.Error("--social before the subcommand was not applied")
	}
}

func TestMakeAuthNeedsAnApp(t *testing.T) {
	t.Chdir(t.TempDir())
	if out, _, code := runCLI(t, "make", "auth", "--json"); code == 0 || !strings.Contains(out, "no_app") {
		t.Errorf("make auth outside an app: exit %d %s", code, out)
	}
	if out, _, code := runCLI(t, "make", "auth", "extra", "--json"); code == 0 || !strings.Contains(out, "usage") {
		t.Errorf("make auth with a name: exit %d %s", code, out)
	}
}
