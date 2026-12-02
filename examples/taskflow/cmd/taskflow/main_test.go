package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/examples/taskflow/app"
)

func TestListenAddrOrder(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", nil, ":8080"},
		{"TASKFLOW_ADDR", map[string]string{"TASKFLOW_ADDR": ":9000"}, ":9000"},
		{"PORT beats TASKFLOW_ADDR", map[string]string{"PORT": "4100", "TASKFLOW_ADDR": ":9000"}, ":4100"},
		{"PORT with host", map[string]string{"PORT": "127.0.0.1:4100"}, "127.0.0.1:4100"},
		{"FLETCH_ADDR beats all", map[string]string{"FLETCH_ADDR": "127.0.0.1:0", "PORT": "4100", "TASKFLOW_ADDR": ":9000"}, "127.0.0.1:0"},
	} {
		got := listenAddr(func(k string) string { return c.env[k] })
		if got != c.want {
			t.Errorf("%s: listenAddr = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestInspectTouchesNoDiskAndReportsTheApp(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("TASKFLOW_DB", "")
	var out bytes.Buffer
	if err := run([]string{"--fletch-inspect"}, &out, os.Getenv); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		t.Errorf("--fletch-inspect left %s behind", e.Name())
	}
	for _, want := range []string{"taskflow.policy", "avatar", "card", "hero"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report does not mention %q:\n%s", want, out.String())
		}
	}
}

type inspectReport struct {
	Subsystems map[string]struct {
		Provider string            `json:"provider"`
		Settings map[string]string `json:"settings"`
	} `json:"subsystems"`
	Assets struct {
		CDN string `json:"cdn"`
	} `json:"assets"`
}

// TestInspectReportsDefaultAndSwappedProviders: --fletch-inspect reports the
// default providers, and with TASKFLOW_SWAP=1 the 1% ones with every secret
// redacted, without touching the disk or connecting to any configured host.
func TestInspectReportsDefaultAndSwappedProviders(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var accepted atomic.Int32
	done := make(chan struct{}, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			c.Close()
			done <- struct{}{}
		}
	}()
	host := "http://" + ln.Addr().String()
	secrets := map[string]string{
		"TASKFLOW_S3_SECRET_KEY":      "s3-secret-key-do-not-leak",
		"TASKFLOW_OIDC_CLIENT_SECRET": "oidc-client-secret-do-not-leak",
		"TASKFLOW_POSTMARK_TOKEN":     "postmark-token-do-not-leak",
		"TASKFLOW_IMGPROXY_KEY":       hex.EncodeToString([]byte("imgproxy-key-do-not-leak")),
		"TASKFLOW_IMGPROXY_SALT":      hex.EncodeToString([]byte("imgproxy-salt-do-not-leak")),
	}
	swapped := map[string]string{
		"TASKFLOW_SWAP":              "1",
		"TASKFLOW_CDN":               "https://cdn.example.com",
		"TASKFLOW_IMGPROXY_URL":      host,
		"TASKFLOW_S3_ENDPOINT":       host,
		"TASKFLOW_S3_BUCKET":         "taskflow",
		"TASKFLOW_S3_ACCESS_KEY":     "AKIATASKFLOW",
		"TASKFLOW_REDIS_URL":         "redis://:redis-password-do-not-leak@" + ln.Addr().String() + "/0",
		"TASKFLOW_OIDC_ISSUER":       host,
		"TASKFLOW_OIDC_CLIENT_ID":    "taskflow",
		"TASKFLOW_OIDC_REDIRECT_URL": host + "/auth/callback",
	}
	for k, v := range secrets {
		swapped[k] = v
	}
	leaks := []string{"redis-password-do-not-leak", "imgproxy-key-do-not-leak", "imgproxy-salt-do-not-leak"}
	for _, v := range secrets {
		leaks = append(leaks, v)
	}

	for _, c := range []struct {
		name      string
		env       map[string]string
		providers map[string]string
		cdn       string
	}{
		{"default", map[string]string{"TASKFLOW_IMGPROXY_URL": host}, map[string]string{
			"assets": "assets.default", "images": "images.local", "storage": "storage.disk", "cache": "cache.memory",
			"sessions": "auth.memorysessions", "mailer": "mail.outbox", "auth": "taskflow.policy",
		}, ""},
		{"swapped", swapped, map[string]string{
			"assets": "importmap", "images": "images.imgproxy", "storage": "storage.s3", "cache": "cache.redis",
			"sessions": "auth.redis", "mailer": "mail.postmark", "auth": "auth.oidc",
		}, "https://cdn.example.com"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			var out bytes.Buffer
			if err := run([]string{"--fletch-inspect"}, &out, func(k string) string { return c.env[k] }); err != nil {
				t.Fatal(err)
			}
			var rep inspectReport
			if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
				t.Fatalf("inspect output is not JSON: %v\n%s", err, out.String())
			}
			for name, want := range c.providers {
				if got := rep.Subsystems[name].Provider; got != want {
					t.Errorf("%s provider %q, want %q", name, got, want)
				}
			}
			if rep.Assets.CDN != c.cdn {
				t.Errorf("assets cdn %q, want %q", rep.Assets.CDN, c.cdn)
			}
			for _, leak := range leaks {
				if strings.Contains(out.String(), leak) {
					t.Errorf("the report contains %q", leak)
				}
			}
			if c.name == "swapped" {
				for sub, keys := range map[string][]string{
					"auth": {"client_secret", "signing_key"}, "storage": {"access_key", "secret_key"}, "mailer": {"token"},
				} {
					for _, k := range keys {
						if got := rep.Subsystems[sub].Settings[k]; got != auth.Redacted {
							t.Errorf("%s %s = %q, want it redacted", sub, k, got)
						}
					}
				}
			}
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				t.Errorf("--fletch-inspect left %s behind", e.Name())
			}
		})
	}

	probe, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	probe.Close()
	<-done
	if n := accepted.Load(); n != 1 {
		t.Errorf("--fletch-inspect connected to the configured hosts %d times", n-1)
	}
}

func TestSwapRefusesToServeWithoutSettings(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	err := run(nil, &bytes.Buffer{}, func(k string) string {
		return map[string]string{"TASKFLOW_SWAP": "1", "TASKFLOW_S3_BUCKET": "taskflow"}[k]
	})
	if err == nil || !strings.Contains(err.Error(), "TASKFLOW_REDIS_URL") || strings.Contains(err.Error(), "TASKFLOW_S3_BUCKET") {
		t.Fatalf("run = %v, want an error naming the unset settings", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		t.Errorf("a refused start left %s behind", e.Name())
	}
}

func TestSwapConfiguresPrewarmPresets(t *testing.T) {
	env := map[string]string{
		"TASKFLOW_IMGPROXY_KEY": "6b6579", "TASKFLOW_IMGPROXY_SALT": "73616c74",
		"TASKFLOW_IMGPROXY_URL": "http://127.0.0.1:1", "TASKFLOW_S3_ENDPOINT": "http://127.0.0.1:1",
		"TASKFLOW_S3_BUCKET": "b", "TASKFLOW_REDIS_URL": "redis://127.0.0.1:1/0",
		"TASKFLOW_OIDC_ISSUER": "http://127.0.0.1:1", "TASKFLOW_OIDC_CLIENT_ID": "c",
		"TASKFLOW_OIDC_REDIRECT_URL": "http://127.0.0.1:1/cb",
	}
	d := app.Deps{Secret: []byte(strings.Repeat("s", 40))}
	closeSwap, err := swap(&d, func(k string) string { return env[k] }, &http.Client{Transport: offline{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSwap()
	if len(d.PrewarmPresets) == 0 {
		t.Fatal("the swapped app does not configure PrewarmPresets")
	}
	for prefix, names := range d.PrewarmPresets {
		if len(names) == 0 {
			t.Errorf("prefix %q has no presets", prefix)
		}
	}
}
