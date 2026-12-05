package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/config"
)

// credentialsDir makes an empty project the working directory, with no
// master key in the environment.
func credentialsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	for _, k := range []string{"FLETCH_MASTER_KEY", "FLETCH_MASTER_KEY_PRODUCTION", "VISUAL", "EDITOR"} {
		t.Setenv(k, "")
	}
	return dir
}

func mustCLI(t *testing.T, args ...string) string {
	t.Helper()
	out, errOut, code := runCLI(t, args...)
	if code != 0 {
		t.Fatalf("fletch %s: exit %d\n%s%s", strings.Join(args, " "), code, out, errOut)
	}
	return out
}

func TestCredentialsInitCreatesKeyFileAndGitignore(t *testing.T) {
	credentialsDir(t)
	out := mustCLI(t, "credentials", "init")
	if strings.Contains(out, readText(t, "config/master.key")[:16]) {
		t.Fatalf("init printed the key: %s", out)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat("config/master.key"); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("key file: %v %v", fi, err)
		}
	}
	key := strings.TrimSpace(readText(t, "config/master.key"))
	plain, err := config.ReadEncryptedFile("config/credentials.yaml.enc", key)
	if err != nil || !strings.Contains(string(plain), "stripe") {
		t.Fatalf("starter file: %q %v", plain, err)
	}
	gi := readText(t, ".gitignore")
	if gi != "config/master.key\nconfig/credentials/*.key\n" {
		t.Fatalf(".gitignore = %q", gi)
	}

	if _, errOut, code := runCLI(t, "credentials", "init"); code != 1 || !strings.Contains(errOut, "refusing to overwrite") {
		t.Fatalf("second init: exit %d %s", code, errOut)
	}

	mustCLI(t, "credentials", "init", "--env", "production")
	if _, err := os.Stat("config/credentials/production.key"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("config/credentials/production.yaml.enc"); err != nil {
		t.Fatal(err)
	}
	if gi := readText(t, ".gitignore"); gi != "config/master.key\nconfig/credentials/*.key\n" {
		t.Fatalf(".gitignore gained duplicates: %q", gi)
	}
}

func TestCredentialsInitKeepsAnExistingGitignoreAndKey(t *testing.T) {
	credentialsDir(t)
	if err := os.WriteFile(".gitignore", []byte("*.db\n/config/master.key"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	mustCLI(t, "credentials", "init")
	if gi := readText(t, ".gitignore"); gi != "*.db\n/config/master.key\nconfig/credentials/*.key\n" {
		t.Fatalf(".gitignore = %q", gi)
	}
	key := readText(t, "config/master.key")
	os.Remove("config/credentials.yaml.enc")
	out := mustCLI(t, "credentials", "init")
	if readText(t, "config/master.key") != key || !strings.Contains(out, "kept the existing") {
		t.Fatalf("an existing key must be reused: %s", out)
	}
}

func TestCredentialsEditSetAndShow(t *testing.T) {
	credentialsDir(t)
	mustCLI(t, "credentials", "init")
	mustCLI(t, "credentials", "edit", "--set", "stripe.secret_key=sk_123", "--set", "mail.password=p=ss word", "--set", "port=5432")
	mustCLI(t, "credentials", "edit", "--set", "stripe.webhook=whsec_1")

	if enc := readText(t, "config/credentials.yaml.enc"); strings.Contains(enc, "sk_123") || !strings.HasPrefix(enc, "FLETCHENC1:") {
		t.Fatalf("credentials are not encrypted: %q", enc)
	}
	shown := mustCLI(t, "credentials", "show")
	for _, want := range []string{"# Encrypted credentials.", "stripe:", "secret_key: sk_123", "webhook: whsec_1", "password: p=ss word", "port: \"5432\""} {
		if !strings.Contains(shown, want) {
			t.Errorf("show lacks %q:\n%s", want, shown)
		}
	}
	if got := mustCLI(t, "credentials", "show", "--get", "stripe.secret_key"); got != "sk_123\n" {
		t.Errorf("--get = %q", got)
	}
	if got := mustCLI(t, "credentials", "show", "--get", "stripe.secret_key", "--redacted"); got != "[REDACTED]\n" {
		t.Errorf("--get --redacted = %q", got)
	}
	red := mustCLI(t, "credentials", "show", "--redacted")
	for _, leak := range []string{"sk_123", "whsec_1", "p=ss", "5432", "replace_me", "Encrypted"} {
		if strings.Contains(red, leak) {
			t.Errorf("--redacted leaks %q:\n%s", leak, red)
		}
	}
	for _, want := range []string{"stripe:", "secret_key:", "webhook:", "password:", "port:", "[REDACTED]"} {
		if !strings.Contains(red, want) {
			t.Errorf("--redacted lost %q:\n%s", want, red)
		}
	}
	sub := mustCLI(t, "credentials", "show", "--get", "stripe", "--redacted")
	if strings.Contains(sub, "sk_123") || !strings.Contains(sub, "secret_key: '[REDACTED]'") {
		t.Errorf("--get stripe --redacted = %q", sub)
	}
	if _, errOut, code := runCLI(t, "credentials", "show", "--get", "stripe.missing"); code != 1 || !strings.Contains(errOut, "not found") {
		t.Errorf("--get missing: exit %d %s", code, errOut)
	}
	if _, errOut, code := runCLI(t, "credentials", "edit", "--set", "stripe.secret_key.deeper=x"); code != 1 || !strings.Contains(errOut, "not a mapping") {
		t.Errorf("--set through a value: exit %d %s", code, errOut)
	}
	if _, errOut, code := runCLI(t, "credentials", "edit", "--set", "stripe=x"); code != 1 || !strings.Contains(errOut, "mapping or list") {
		t.Errorf("--set over a mapping: exit %d %s", code, errOut)
	}
	if _, _, code := runCLI(t, "credentials", "edit", "--set", "novalue"); code != 2 {
		t.Errorf("--set without =: exit %d", code)
	}
}

func TestCredentialsEditFromFile(t *testing.T) {
	credentialsDir(t)
	mustCLI(t, "credentials", "init")
	if err := os.WriteFile("new.yaml", []byte("api:\n  key: abc\n"), 0o600); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	mustCLI(t, "credentials", "edit", "--from-file", "new.yaml")
	if got := mustCLI(t, "credentials", "show", "--get", "api.key"); got != "abc\n" {
		t.Fatalf("--get = %q", got)
	}
	before := readText(t, "config/credentials.yaml.enc")
	for name, body := range map[string]string{"bad.yaml": "a: [unclosed\n", "list.yaml": "- a\n- b\n"} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatalf("os.WriteFile: %v", err)
		}
		if _, errOut, code := runCLI(t, "credentials", "edit", "--from-file", name); code != 1 || !strings.Contains(errOut, "not saved") {
			t.Errorf("%s: exit %d %s", name, code, errOut)
		}
	}
	if readText(t, "config/credentials.yaml.enc") != before {
		t.Error("an invalid file replaced the credentials")
	}
	if _, errOut, code := runCLI(t, "credentials", "edit", "--from-file", "new.yaml", "--set", "a=b"); code != 2 || !strings.Contains(errOut, "cannot be used together") {
		t.Errorf("both flags: exit %d %s", code, errOut)
	}
}

func TestCredentialsEditStartsEmptyWhenOnlyTheKeyExists(t *testing.T) {
	credentialsDir(t)
	key, _ := config.GenerateKey()
	if err := config.WriteKeyFile("config/credentials/staging.key", key); err != nil {
		t.Fatal(err)
	}
	mustCLI(t, "credentials", "edit", "--env", "staging", "--set", "a.b=c")
	if got := mustCLI(t, "credentials", "show", "--env", "staging", "--get", "a.b"); got != "c\n" {
		t.Fatalf("got %q", got)
	}
}

func TestCredentialsNeedAKey(t *testing.T) {
	credentialsDir(t)
	if _, errOut, code := runCLI(t, "credentials", "edit", "--set", "a=b"); code != 1 || !strings.Contains(errOut, "fletch credentials init") {
		t.Errorf("edit without a key: exit %d %s", code, errOut)
	}
	key, _ := config.GenerateKey()
	t.Setenv("FLETCH_MASTER_KEY", key)
	if _, errOut, code := runCLI(t, "credentials", "show"); code != 1 || !strings.Contains(errOut, "does not exist") {
		t.Errorf("show without a file: exit %d %s", code, errOut)
	}
	other, _ := config.GenerateKey()
	mustCLI(t, "credentials", "edit", "--set", "a=b")
	t.Setenv("FLETCH_MASTER_KEY", other)
	if _, errOut, code := runCLI(t, "credentials", "show"); code != 1 || !strings.Contains(errOut, "wrong key") {
		t.Errorf("show with the wrong key: exit %d %s", code, errOut)
	}
	if _, _, code := runCLI(t, "credentials", "init", "--env", "../x"); code != 2 {
		t.Errorf("bad env name: exit %d", code)
	}
}

func TestCredentialsEditInEditor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the editor is a shell script")
	}
	dir := credentialsDir(t)
	mustCLI(t, "credentials", "init")

	if _, errOut, code := runCLI(t, "credentials", "edit"); code != 1 || !strings.Contains(errOut, "VISUAL") {
		t.Fatalf("no editor: exit %d %s", code, errOut)
	}

	script := filepath.Join(dir, "ed.sh")
	record := filepath.Join(dir, "tmp-path")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' \"$1\" > "+record+"\nstat -f %Lp \"$1\" >> "+record+" 2>/dev/null || stat -c %a \"$1\" >> "+record+"\nprintf 'db:\\n  password: from-editor\\n' > \"$1\"\n"), 0o755); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	t.Setenv("EDITOR", "/bin/false")
	t.Setenv("VISUAL", script)
	mustCLI(t, "credentials", "edit")
	if got := mustCLI(t, "credentials", "show", "--get", "db.password"); got != "from-editor\n" {
		t.Fatalf("got %q", got)
	}
	rec := strings.SplitN(readText(t, "tmp-path"), "\n", 2)
	if _, err := os.Stat(rec[0]); err == nil {
		t.Errorf("the temporary plaintext %s was left behind", rec[0])
	}
	if !strings.HasPrefix(strings.TrimSpace(rec[1]), "600") {
		t.Errorf("temporary file mode = %q, want 600", rec[1])
	}

	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'a: [broken\\n' > \"$1\"\n"), 0o755); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if _, errOut, code := runCLI(t, "credentials", "edit"); code != 1 || !strings.Contains(errOut, "not saved") {
		t.Errorf("invalid edit: exit %d %s", code, errOut)
	}
	if got := mustCLI(t, "credentials", "show", "--get", "db.password"); got != "from-editor\n" {
		t.Errorf("an invalid edit changed the credentials: %q", got)
	}

	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if out := mustCLI(t, "credentials", "edit"); !strings.Contains(out, "no changes") {
		t.Errorf("unchanged edit: %q", out)
	}
}

func TestSetYAMLPathKeepsCommentsAndOrder(t *testing.T) {
	in := "# top\nb: 1\n# about a\na:\n  x: old # why\n"
	out, err := setYAMLPath([]byte(in), []string{"a", "x"}, "new")
	if err != nil {
		t.Fatal(err)
	}
	want := "# top\nb: 1\n# about a\na:\n  x: new # why\n"
	if string(out) != want {
		t.Fatalf("got %q, want %q", out, want)
	}
	if bytes.Contains(out, []byte("\t")) {
		t.Fatal("tabs in YAML")
	}
}

func readText(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCredentialsEditRejectsMultiDocumentAndNonMapping(t *testing.T) {
	dir := credentialsDir(t)
	mustCLI(t, "credentials", "init")
	mustCLI(t, "credentials", "edit", "--set", "db.password=kept")
	before, err := os.ReadFile("config/credentials.yaml.enc")
	if err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]string{
		"a: 1\n---\nb: 2\n": "more than one document",
		"- a\n- b\n":        "must be a mapping",
		"plain scalar\n":    "must be a mapping",
	} {
		src := filepath.Join(dir, "in.yaml")
		if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
			t.Fatalf("os.WriteFile: %v", err)
		}
		if _, errOut, code := runCLI(t, "credentials", "edit", "--from-file", src); code != 1 || !strings.Contains(errOut, "not saved") || !strings.Contains(errOut, want) {
			t.Errorf("--from-file %q: exit %d %s", body, code, errOut)
		}
		if runtime.GOOS != "windows" {
			script := filepath.Join(dir, "ed.sh")
			if err := os.WriteFile(script, []byte("#!/bin/sh\ncp "+src+" \"$1\"\n"), 0o755); err != nil {
				t.Fatalf("os.WriteFile: %v", err)
			}
			t.Setenv("VISUAL", script)
			if _, errOut, code := runCLI(t, "credentials", "edit"); code != 1 || !strings.Contains(errOut, want) {
				t.Errorf("editor %q: exit %d %s", body, code, errOut)
			}
		}
	}
	after, _ := os.ReadFile("config/credentials.yaml.enc")
	if !bytes.Equal(before, after) {
		t.Fatal("a rejected edit changed the encrypted file")
	}
}

func TestCredentialsEditRejectsNullAndDuplicateKeys(t *testing.T) {
	dir := credentialsDir(t)
	mustCLI(t, "credentials", "init")
	mustCLI(t, "credentials", "edit", "--set", "db.password=kept")
	before, err := os.ReadFile("config/credentials.yaml.enc")
	if err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]string{
		"null\n":                              "must be a mapping",
		"~\n":                                 "must be a mapping",
		"db:\n  password: a\n  password: b\n": `duplicate key "db.password"`,
		"api_key: a\ndb: {password: x}\napi_key: b\n": `duplicate key "api_key"`,
	} {
		src := filepath.Join(dir, "in.yaml")
		if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, errOut, code := runCLI(t, "credentials", "edit", "--from-file", src); code == 0 || !strings.Contains(errOut, "not saved") || !strings.Contains(errOut, want) {
			t.Errorf("--from-file %q: exit %d %s", body, code, errOut)
		}
	}
	after, _ := os.ReadFile("config/credentials.yaml.enc")
	if !bytes.Equal(before, after) {
		t.Fatal("a rejected edit changed the encrypted file")
	}
	if out := mustCLI(t, "credentials", "show"); !strings.Contains(out, "kept") {
		t.Errorf("existing credentials should be intact: %s", out)
	}
}

func TestCredentialsEditTempDirIsPrivateAndCleanupErrorsSurface(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the editor is a shell script")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := credentialsDir(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	mustCLI(t, "credentials", "init")
	record := filepath.Join(dir, "rec")
	script := filepath.Join(dir, "ed.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nd=$(dirname \"$1\")\nprintf '%s\\n' \"$d\" > "+record+"\n(stat -f %Lp \"$d\" 2>/dev/null || stat -c %a \"$d\") >> "+record+"\nprintf 'k: v1\\n' > \"$1\"\n"), 0o755); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	t.Setenv("VISUAL", script)
	mustCLI(t, "credentials", "edit")
	rec := strings.Split(strings.TrimSpace(readText(t, "rec")), "\n")
	if len(rec) != 2 || rec[1] != "700" || !strings.HasPrefix(filepath.Base(rec[0]), "fletch-cred-") {
		t.Fatalf("temp dir record = %q, want a fletch-cred-* dir with mode 700", rec)
	}
	if _, err := os.Stat(rec[0]); err == nil {
		t.Fatalf("temp dir %s was left behind", rec[0])
	}

	if err := os.WriteFile(script, []byte("#!/bin/sh\nd=$(dirname \"$1\")\nprintf '%s\\n' \"$d\" > "+record+"\nprintf 'k: v2\\n' > \"$1\"\nchmod 500 \"$d\"\n"), 0o755); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	t.Cleanup(func() {
		if d := strings.TrimSpace(readText(t, record)); d != "" {
			_ = os.Chmod(d, 0o700)
			os.RemoveAll(d)
		}
	})
	_, errOut, code := runCLI(t, "credentials", "edit")
	if code != 1 || !strings.Contains(errOut, "delete them by hand") {
		t.Fatalf("cleanup failure must be reported: exit %d %s", code, errOut)
	}
	if got := mustCLI(t, "credentials", "show", "--get", "k"); got != "v2\n" {
		t.Errorf("the edit should still be saved, got %q", got)
	}
	left, err := os.ReadFile(filepath.Join(strings.TrimSpace(readText(t, record)), "credentials.yaml"))
	if err != nil || len(left) == 0 || len(bytes.Trim(left, "\x00")) != 0 {
		t.Errorf("the leftover temp file should be zeroed, got %q, %v", left, err)
	}
}
