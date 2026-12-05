package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

func TestBuildURL(t *testing.T) {
	post := ax.RouteInfo{Method: "GET", Pattern: "/posts/{id:[0-9]+}/{slug}", Name: "post"}
	files := ax.RouteInfo{Method: "GET", Pattern: "/files/{path...}", Name: "file"}
	tenant := ax.RouteInfo{Method: "GET", Host: "{tenant}.example.com", Pattern: "/dashboard/{tab}", Name: "dash"}
	for name, c := range map[string]struct {
		route  ax.RouteInfo
		params map[string]string
		base   string
		want   urlForResult
	}{
		"path only": {post, map[string]string{"id": "7", "slug": "hello world"}, "",
			urlForResult{Name: "post", Method: "GET", Pattern: post.Pattern, Path: "/posts/7/hello%20world", URL: "/posts/7/hello%20world"}},
		"with base": {post, map[string]string{"id": "7", "slug": "x"}, "http://localhost:3000/",
			urlForResult{Name: "post", Method: "GET", Pattern: post.Pattern, Path: "/posts/7/x", URL: "http://localhost:3000/posts/7/x", Absolute: true}},
		"catch-all": {files, map[string]string{"path": "a b/c.txt"}, "",
			urlForResult{Name: "file", Method: "GET", Pattern: files.Pattern, Path: "/files/a%20b/c.txt", URL: "/files/a%20b/c.txt"}},
		"host group": {tenant, map[string]string{"tenant": "Acme", "tab": "billing"}, "",
			urlForResult{Name: "dash", Method: "GET", Pattern: tenant.Pattern, Host: tenant.Host, Path: "/dashboard/billing", URL: "https://acme.example.com/dashboard/billing", Absolute: true}},
		"host group, http base": {tenant, map[string]string{"tenant": "acme", "tab": "x"}, "http://localhost:3000",
			urlForResult{Name: "dash", Method: "GET", Pattern: tenant.Pattern, Host: tenant.Host, Path: "/dashboard/x", URL: "http://acme.example.com/dashboard/x", Absolute: true}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := buildURL(c.route, c.params, c.base)
			if err != nil || got != c.want {
				t.Fatalf("got %+v, %v\nwant %+v", got, err, c.want)
			}
		})
	}
	for name, c := range map[string]struct {
		route  ax.RouteInfo
		params map[string]string
		base   string
		code   string
	}{
		"missing param":   {post, map[string]string{"id": "7"}, "", "bad_params"},
		"constraint":      {post, map[string]string{"id": "seven", "slug": "x"}, "", "bad_params"},
		"unknown param":   {post, map[string]string{"id": "7", "slug": "x", "extra": "1"}, "", "bad_params"},
		"bad host label":  {tenant, map[string]string{"tenant": "a.b", "tab": "x"}, "", "bad_params"},
		"bad base":        {post, map[string]string{"id": "7", "slug": "x"}, "ftp://x", "bad_arguments"},
		"invalid pattern": {ax.RouteInfo{Method: "GET", Pattern: "/{", Name: "broken"}, nil, "", "bad_route"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := buildURL(c.route, c.params, c.base)
			var te *ax.ToolError
			if !errors.As(err, &te) || te.Code != c.code {
				t.Fatalf("err = %v, want code %s", err, c.code)
			}
		})
	}
}

func TestRecordRuleTool(t *testing.T) {
	t.Chdir(t.TempDir())
	env := toolEnv{stderr: os.Stderr}
	out, err := env.callTool(context.Background(), "record_rule", json.RawMessage(`{"title":"Use Nock","rule":"Query through Nock.","globs":["modules/**/*.go"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var res ax.RecordResult
	if json.Unmarshal(out, &res) != nil || res.Path != ".ai/rules/use-nock.md" || !res.Created {
		t.Fatalf("result = %s", out)
	}
	if b, err := os.ReadFile(filepath.Join(".ai", "rules", "index.md")); err != nil || !strings.Contains(string(b), "[Use Nock](use-nock.md)") {
		t.Fatalf("index: %s %v", b, err)
	}
	_, err = env.callTool(context.Background(), "record_rule", json.RawMessage(`{"title":"../../../escape","rule":"x","globs":["../x"]}`))
	var te *ax.ToolError
	if !errors.As(err, &te) || te.Code != "bad_arguments" {
		t.Fatalf("traversal: %v", err)
	}
	if _, err := os.Stat(filepath.Join("..", "escape.md")); err == nil {
		t.Fatal("record_rule wrote outside .ai/rules")
	}
}

func TestSchemaLiveNeedsDev(t *testing.T) {
	t.Chdir(t.TempDir())
	env := toolEnv{stderr: os.Stderr}
	_, err := env.callTool(context.Background(), "schema", json.RawMessage(`{"live":true}`))
	var te *ax.ToolError
	if !errors.As(err, &te) || te.Code != "dev_not_running" {
		t.Fatalf("schema live without fletch dev: %v", err)
	}
}

// TestDevForwardsLiveSchemaAndDBConnections: with fletch dev running, the
// static schema (live:true) and db_connections tools reach the app, and
// browser_logs is answered by fletch dev itself.
func TestDevForwardsLiveSchemaAndDBConnections(t *testing.T) {
	dir := t.TempDir()
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	closeAX, err := s.listenAX(dir, ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAX()
	s.rebuild(t.Context())
	s.browser.add(browserLog{Level: "error", Kind: "error", Message: "boom"})
	t.Chdir(dir)

	env := toolEnv{stderr: os.Stderr}
	for tool, want := range map[string]string{
		"schema":         `"tables":[{"name":"stub"`,
		"db_connections": `"in_use":1`,
		"browser_logs":   `"message":"boom"`,
	} {
		args := `{}`
		if tool == "schema" {
			args = `{"live":true}`
		}
		out, err := env.callTool(t.Context(), tool, json.RawMessage(args))
		if err != nil || !strings.Contains(string(out), want) {
			t.Errorf("%s: %s %v", tool, out, err)
		}
	}
	if got := devProxyURL("."); got != ts.URL {
		t.Errorf("devProxyURL = %q, want %q", got, ts.URL)
	}
}
