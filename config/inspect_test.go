package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectUntypedRedacts(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	if err := os.MkdirAll(filepath.Join(cfg, "environments"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cfg, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("app.yaml", "app:\n  name: demo\ndb:\n  url: postgres://u:RAW_PW@h/db\n  plain: https://example.com/a\nmail:\n  api_key: sk_RAW_KEY\n  tags: [a, b]\n")
	write("environments/production.yaml", "app:\n  name: prod-demo\n")
	key, _ := GenerateKey()
	if err := WriteEncryptedFile(filepath.Join(cfg, "credentials.yaml.enc"), []byte("stripe:\n  account: acct_RAW_ACCT\n"), key); err != nil {
		t.Fatal(err)
	}
	rep, err := Inspect(WithDir(cfg), WithEnv("production"), WithMasterKey(key), WithDotEnvDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := rep.MarshalJSON()
	if strings.Contains(string(b), "RAW_") {
		t.Fatalf("raw secret in report: %s", b)
	}
	if e, ok := rep.Lookup("app.name"); !ok || e.Value != "prod-demo" || e.Secret || !strings.Contains(e.Source, "production.yaml") {
		t.Fatalf("app.name = %+v", e)
	}
	if e, _ := rep.Lookup("stripe.account"); !e.Secret || e.Value != "[REDACTED]" || !strings.HasPrefix(e.Source, "credentials:") {
		t.Fatalf("stripe.account = %+v", e)
	}
	if e, _ := rep.Lookup("mail.api_key"); !e.Secret || e.Value != "[REDACTED]" {
		t.Fatalf("mail.api_key = %+v", e)
	}
	if e, _ := rep.Lookup("db.url"); !e.Secret || e.Value != "[REDACTED]" {
		t.Fatalf("db.url = %+v", e)
	}
	if e, _ := rep.Lookup("db.plain"); e.Secret || e.Value != "https://example.com/a" {
		t.Fatalf("db.plain = %+v", e)
	}
	if e, _ := rep.Lookup("mail.tags"); e.Value != `["a","b"]` {
		t.Fatalf("mail.tags = %+v", e)
	}
}

func TestInspectReportsProblems(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.yaml"), []byte("a: ${NOPE_UNSET_VAR:?needed}\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	_, err := Inspect(WithDir(dir), WithDotEnvDir(dir))
	if err == nil || !strings.Contains(err.Error(), "needed") {
		t.Fatalf("err = %v", err)
	}
}
