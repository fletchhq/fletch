package runner

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"go/format"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

//go:embed authscaffold
var authScaffold embed.FS

const (
	totpModule    = fletchModule + "/auth/totp"
	oauthModule   = fletchModule + "/auth/oauth"
	passkeyModule = fletchModule + "/auth/passkey"
)

// authData fills the auth templates. Their delimiters are [[ ]] because the
// Go and Crest sources use { }.
type authData struct {
	Module, Layouts  string
	Social, Passkeys bool
}

type authFile struct {
	src, dst string
	// verbatim files are copied, not rendered.
	verbatim bool
	// optional files are written only when cond is true.
	cond bool
}

func (m *maker) authFiles(d authData) []authFile {
	mod := "modules/auth/"
	files := []authFile{
		{src: "module/module.go.tmpl", dst: mod + "module.go", cond: true},
		{src: "module/options.go.tmpl", dst: mod + "options.go", cond: true},
		{src: "module/schema.go.tmpl", dst: mod + "schema.go", cond: true},
		{src: "module/service.go.tmpl", dst: mod + "service.go", cond: true},
		{src: "module/handlers.go.tmpl", dst: mod + "handlers.go", cond: true},
		{src: "module/module_test.go.tmpl", dst: mod + "module_test.go", cond: true},
		{src: "module/social.go.tmpl", dst: mod + "social.go", cond: d.Social},
		{src: "module/passkeys.go.tmpl", dst: mod + "passkeys.go", cond: d.Passkeys},
		{src: "views/views.go.tmpl", dst: mod + "views/views.go", cond: true},
		{src: "js/passkeys.js", dst: "resources/js/passkeys.js", cond: d.Passkeys, verbatim: true},
	}
	for _, v := range []string{"register", "login", "forgot_password", "reset_password", "magic_link", "message", "mfa_setup", "mfa_codes", "mfa_challenge", "sessions", "account"} {
		files = append(files, authFile{src: "views/" + v + ".crest.tmpl", dst: mod + "views/" + v + ".crest", cond: true})
	}
	for _, e := range []string{"verify_email", "reset_password", "magic_link"} {
		files = append(files,
			authFile{src: "emails/" + e + ".go.tmpl", dst: "ui/emails/" + e + ".go", cond: true},
			authFile{src: "emails/" + e + ".crest.tmpl", dst: "ui/emails/" + e + ".crest", cond: true})
	}
	return files
}

// auth is fletch make auth [--social] [--passkeys].
func (m *maker) auth(ctx context.Context, stderr io.Writer) error {
	if _, err := os.Stat(filepath.Join("modules", "auth")); err == nil && !m.force {
		return &makeError{Code: "file_exists", Message: "modules/auth exists; pass --force to overwrite it", Hint: "pass --force to overwrite it"}
	}
	mod, err := modulePath()
	if err != nil {
		return err
	}
	data := authData{Module: mod, Layouts: layoutsDir(), Social: m.social, Passkeys: m.passkeys}
	files := m.authFiles(data)
	for _, f := range files {
		if f.cond && pathExists(f.dst) && !m.force && !strings.HasPrefix(f.dst, "modules/auth/") {
			return &makeError{Code: "file_exists", Message: fmt.Sprintf("%s exists; pass --force to overwrite it", f.dst), Hint: "pass --force to overwrite it"}
		}
	}
	fresh := !pathExists(filepath.Join("modules", "auth"))
	requires := []string{totpModule}
	if m.social {
		requires = append(requires, oauthModule)
	}
	if m.passkeys {
		requires = append(requires, passkeyModule)
	}
	var rerr error
	m.edit("go.mod", func() bool {
		rerr = m.ensureRequires(requires...)
		return rerr == nil
	})
	if rerr != nil {
		return rerr
	}
	for _, f := range files {
		if !f.cond {
			if m.force {
				_ = os.Remove(f.dst)
			}
			continue
		}
		raw, err := authScaffold.ReadFile("authscaffold/" + f.src)
		if err != nil {
			return err
		}
		out := string(raw)
		if !f.verbatim {
			if out, err = renderAuthTemplate(f.src, out, data); err != nil {
				return err
			}
		}
		if strings.HasSuffix(f.dst, ".go") {
			src, err := format.Source([]byte(out))
			if err != nil {
				return fmt.Errorf("%s: %w", f.dst, err)
			}
			out = string(src)
		}
		if err := m.write(f.dst, out); err != nil {
			return err
		}
	}
	for _, f := range []struct{ ext, content string }{{".go", emailLayoutGoTemplate}, {".crest", emailLayoutCrestTemplate}} {
		if pathExists("ui/emails/layout" + f.ext) {
			continue
		}
		if err := m.write("ui/emails/layout"+f.ext, f.content); err != nil {
			return err
		}
	}
	if err := genNock(".", io.Discard); err != nil {
		return err
	}
	for _, dir := range []string{"./modules/auth/views", "./ui/emails"} {
		if err := genViews(ctx, dir, stderr); err != nil {
			return err
		}
	}
	var mounted bool
	m.edit("bootstrap/app.go", func() bool {
		var merr error
		mounted, merr = mountInBootstrap("auth")
		return merr == nil
	})
	if !mounted {
		m.hint("mount it in bootstrap/app.go: import %s/modules/auth and add auth.New(db) to app.Mount(...)", mod)
	}
	if fresh {
		var out bytes.Buffer
		if code := dbGenerate([]string{"create_auth", "--non-interactive"}, &out, stderr); code != 0 {
			return fmt.Errorf("fletch db generate failed: %s", strings.TrimSpace(out.String()))
		}
		if i := strings.Index(out.String(), "database/migrations/"); i >= 0 {
			m.res.Files = append(m.res.Files, strings.Fields(out.String()[i:])[0])
		}
	} else {
		m.hint("fletch db generate to review what changed in the tables; a migration that drops one deletes its data")
	}
	m.hint("set AUTH_SECRET (32+ random bytes, required in production) and APP_URL; sessions end at every restart without AUTH_SECRET")
	m.hint("fletch db migrate (or start the app: it migrates on start), and configure mail in config/mail.yaml so the emails reach people")
	if m.social {
		m.hint("set GOOGLE_CLIENT_ID/GOOGLE_CLIENT_SECRET and GITHUB_CLIENT_ID/GITHUB_CLIENT_SECRET; the callbacks are APP_URL/auth/oauth/<provider>/callback")
	}
	if m.passkeys {
		m.hint("passkeys bind to the host of APP_URL; resources/js/passkeys.js runs the browser ceremonies")
	}
	return nil
}

func renderAuthTemplate(name, src string, d authData) (string, error) {
	t, err := template.New(name).Delims("[[", "]]").Parse(src)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, d); err != nil {
		return "", err
	}
	return b.String(), nil
}
