package fletch

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/devtls"
)

func TestServeDevHTTPS(t *testing.T) {
	clearDevEnv(t)
	home := t.TempDir()
	t.Setenv("FLETCH_HOME", home)
	s := serveCLI(t, dashApp(t), "--dev", "--https")
	host := devHostLabel(programName()) + ".localhost"
	u, err := url.Parse(s.appURL)
	if err != nil || u.Scheme != "https" || u.Hostname() != host {
		t.Fatalf("banner app URL %q, want https://%s:<port>\n%s", s.appURL, host, strings.Join(s.banner, "\n"))
	}
	if strings.Contains(strings.Join(s.banner, "\n"), "Network:") {
		t.Error("the HTTPS banner shows a network URL the certificate does not name")
	}
	ca, err := devtls.NewStore(home).EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(home + "/ca/rootCA-key.pem"); err != nil {
		t.Fatalf("no CA under FLETCH_HOME: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:"+u.Port())
		},
	}}
	resp, err := client.Get(s.appURL + "/hello")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello" || resp.TLS == nil {
		t.Errorf("GET %s/hello = %d %q", s.appURL, resp.StatusCode, body)
	}

	var ov struct {
		AppURL string     `json:"app_url"`
		TLS    devTLSInfo `json:"tls"`
		Status map[string]statusPill
	}
	code, raw, _ := dashGet(t, s.dashURL+"/api/overview")
	if code != 200 || json.Unmarshal(raw, &ov) != nil || ov.AppURL != s.appURL || !ov.TLS.Enabled || ov.Status["tls"].State != "ok" {
		t.Errorf("overview = %d %s", code, raw)
	}
}

func TestServeHTTPSNeedsDev(t *testing.T) {
	clearDevEnv(t)
	t.Setenv("FLETCH_HOME", t.TempDir())
	var out bytes.Buffer
	err := cliApp().runCLI(context.Background(), []string{"serve", "--addr", "127.0.0.1:0", "--https"}, strings.NewReader(""), &out, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--https is for local development") {
		t.Fatalf("err = %v", err)
	}
}

func TestDevHostLabel(t *testing.T) {
	for in, want := range map[string]string{"shop": "shop", "Shop_App.test": "shop-app-test", "__debug_bin": "debug-bin", "...": "app"} {
		if got := devHostLabel(in); got != want {
			t.Errorf("devHostLabel(%q) = %q, want %q", in, got, want)
		}
	}
}
