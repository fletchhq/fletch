package fletch

import (
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/config"
)

type configPayload struct {
	Configured  bool           `json:"configured"`
	Env         string         `json:"env"`
	LoadedFiles []string       `json:"loaded_files"`
	Entries     []config.Entry `json:"entries"`
}

func TestDashConfigNotConfigured(t *testing.T) {
	clearDevEnv(t)
	s := newDashServer(t, New())
	code, body, _ := s.do(http.MethodGet, "/api/config", nil, http.Header{})
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	want := `{"configured":false,"entries":[],"env":"","loaded_files":[]}`
	if got := strings.TrimSpace(string(body)); got != want {
		t.Fatalf("body = %s, want %s", got, want)
	}
}

func TestDashConfigRedactsSecrets(t *testing.T) {
	clearDevEnv(t)
	a := New()
	// Bypass WithConfigReport so the handler's own redaction is what is tested.
	a.configReport = &config.Report{
		Env:         "production",
		LoadedFiles: []string{"config/app.yaml"},
		Entries: []config.Entry{
			{Path: "app.name", Value: "demo", Source: "yaml:config/app.yaml"},
			{Path: "stripe.secret_key", EnvVar: "STRIPE_SECRET_KEY", Value: "sk_live_RAW_SECRET", Source: "credentials:config/credentials.yaml.enc", Secret: true},
		},
	}
	s := newDashServer(t, a)
	var got configPayload
	s.json(http.MethodGet, "/api/config", nil, 200, &got)
	if !got.Configured || got.Env != "production" || len(got.LoadedFiles) != 1 || len(got.Entries) != 2 {
		t.Fatalf("payload = %+v", got)
	}
	_, raw, _ := s.do(http.MethodGet, "/api/config", nil, http.Header{})
	if strings.Contains(string(raw), "RAW_SECRET") {
		t.Fatalf("raw secret on the wire: %s", raw)
	}
	if e := got.Entries[1]; e.Value != "[REDACTED]" || !e.Secret || e.EnvVar != "STRIPE_SECRET_KEY" {
		t.Fatalf("secret entry = %+v", e)
	}
	if got.Entries[0].Value != "demo" {
		t.Fatalf("plain entry = %+v", got.Entries[0])
	}
}

func TestDashConfigPanelIDReserved(t *testing.T) {
	if !strings.Contains(strings.Join(reservedPanelIDs, ","), "config") {
		t.Fatal("config must be a reserved panel ID")
	}
}

func TestDashConfigWireNeverLeaksNestedOrURLSecrets(t *testing.T) {
	clearDevEnv(t)
	type cfg struct {
		Vault struct {
			Addr string
			Opts map[string]string
		} `secret:"true"`
		Credentials struct{ Host string }
		Upstream    string
		Port        int `secret:"true"`
	}
	fsys := fstest.MapFS{"app.yaml": {Data: []byte("vault: {addr: RAW_ADDR, opts: {r: RAW_OPT}}\ncredentials: {host: RAW_HOST}\nupstream: postgres://u:RAW_PW@db/x\nport: RAW_PORT\n")}}
	_, rep, err := config.LoadWithReport[cfg](config.WithFS(fsys), config.WithNoDotEnv())
	if err == nil || strings.Contains(err.Error(), "RAW_") {
		t.Fatalf("want a parse error without the secret value, got %v", err)
	}
	rep.Entries = append(rep.Entries, config.Entry{Path: "zz.api_token", Value: "RAW_UNFLAGGED"})
	a := New()
	a.configReport = rep
	s := newDashServer(t, a)
	code, raw, _ := s.do(http.MethodGet, "/api/config", nil, http.Header{})
	if code != 200 {
		t.Fatalf("status %d: %s", code, raw)
	}
	if strings.Contains(string(raw), "RAW_") {
		t.Fatalf("raw secret on the wire: %s", raw)
	}
	if !strings.Contains(string(raw), "postgres://u:xxxxx@db/x") {
		t.Fatalf("masked URL missing: %s", raw)
	}
}
