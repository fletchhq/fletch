package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/ai/mcp"
	"github.com/fletchhq/fletch/ai/mcp/mcptest"
)

func TestMain(m *testing.M) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		if err := fixture().ServeStdio(context.Background(), os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// exercise runs the client surface against the fixture server.
func exercise(t *testing.T, c *mcp.Client) {
	t.Helper()
	ctx := context.Background()
	tools, err := c.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*mcp.RemoteTool{}
	for _, tl := range tools {
		byName[tl.Name()] = tl
	}
	if len(tools) != 6 || byName["weather"].OutputSchema() == nil || !byName["lookup"].ReadOnly() || byName["lookup"].Destructive() ||
		byName["refund"].ReadOnly() || !byName["refund"].Destructive() || byName["echo"].Description() != "Echo the arguments" {
		t.Fatalf("tools: %+v", tools)
	}
	if out, err := byName["weather"].Call(ctx, json.RawMessage(`{"city":"Lima"}`)); err != nil || string(out) != `{"city":"Lima","temp":21.5}` {
		t.Fatalf("weather: %s %v", out, err)
	}
	if out, err := byName["refund"].Call(ctx, nil); err != nil || string(out) != `"refunded"` {
		t.Fatalf("refund: %s %v", out, err)
	}
	var te *mcp.ToolError
	if _, err := byName["weather"].Call(ctx, json.RawMessage(`{}`)); !errors.As(err, &te) || te.Message != "city is required" {
		t.Fatalf("tool error: %v", err)
	}
	var re *mcp.RPCError
	if _, err := c.CallTool(ctx, "missing", nil); !errors.As(err, &re) || re.Code != mcp.CodeInvalidParams {
		t.Fatalf("unknown tool: %v", err)
	}

	res, err := c.Resources(ctx)
	if err != nil || len(res) != 2 {
		t.Fatalf("resources: %v %v", res, err)
	}
	for _, r := range res {
		b, err := r.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[string]string{"guide": "# Guide\n\nHello.", "logo": "\x89PNG"}[r.Name]; string(b) != want {
			t.Errorf("read %s = %q", r.Name, b)
		}
	}
	tmpls, err := c.ResourceTemplates(ctx)
	if err != nil || len(tmpls) != 1 {
		t.Fatalf("templates: %v %v", tmpls, err)
	}
	if b, err := tmpls[0].Read(ctx, map[string]string{"id": "a b", "rest": "x/y"}); err != nil || string(b) != `{"id":"a b","rest":"x/y"}` {
		t.Fatalf("template read: %s %v", b, err)
	}
	prompts, err := c.Prompts(ctx)
	if err != nil || len(prompts) != 1 || len(prompts[0].Args) != 2 || !prompts[0].Args[0].Required {
		t.Fatalf("prompts: %+v %v", prompts, err)
	}
	if msgs, err := prompts[0].Get(ctx, map[string]string{"lang": "Zig", "style": "!"}); err != nil || len(msgs) != 1 || msgs[0].Text != "Review this Zig code!" || msgs[0].Role != "user" {
		t.Fatalf("prompt: %+v %v", msgs, err)
	}
}

func TestClientHTTPEveryRevision(t *testing.T) {
	var deletes atomic.Int32
	h := fixture().Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	for _, v := range mcp.SupportedProtocols() {
		t.Run(v, func(t *testing.T) {
			c, err := mcp.Dial(context.Background(), srv.URL, mcp.WithProtocolVersion(v))
			if err != nil {
				t.Fatal(err)
			}
			if info := c.Info(); info.Protocol != v || info.Name != "fixture" || info.Version != "1.2.3" {
				t.Fatalf("info = %+v", info)
			}
			exercise(t, c)
			before := deletes.Load()
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if sent := deletes.Load() - before; (v == mcp.LatestProtocol) != (sent == 0) {
				t.Errorf("DELETEs on close = %d", sent)
			}
		})
	}
}

func TestClientFallsBackToInitialize(t *testing.T) {
	h := fixture().Handler()
	var sawInitialize atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"server/discover"`)) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32022,"message":"stateful server","data":{"supported":["2025-11-25"]}}}`)
			return
		}
		sawInitialize.Store(sawInitialize.Load() || bytes.Contains(body, []byte(`"initialize"`)))
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c, err := mcp.Dial(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.Info().Protocol != "2025-11-25" || !sawInitialize.Load() {
		t.Fatalf("info = %+v", c.Info())
	}
	exercise(t, c)
}

func TestClientReadsSSEAnswers(t *testing.T) {
	h := fixture().Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Accept", "text/event-stream")
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c, err := mcp.Dial(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	exercise(t, c)
}

func TestClientBearer(t *testing.T) {
	srv := httptest.NewServer(fixture(
		mcp.WithProtectedResource(mcp.ResourceMetadata{Resource: "https://api.example.com/mcp"}),
		mcp.WithAuthenticator(func(ctx context.Context, token string) (context.Context, error) {
			if token != "s3cret" {
				return nil, errors.New("bad")
			}
			return ctx, nil
		}),
	).Handler())
	defer srv.Close()
	_, err := mcp.Dial(context.Background(), srv.URL)
	var he *mcp.HTTPError
	if !errors.As(err, &he) || he.StatusCode != 401 || !strings.Contains(he.WWWAuthenticate, "resource_metadata=") {
		t.Fatalf("no token: %v", err)
	}
	c, err := mcp.Dial(context.Background(), srv.URL, mcp.WithBearer(func(context.Context) (string, error) { return "s3cret", nil }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	exercise(t, c)
}

func TestClientInMemory(t *testing.T) {
	for _, v := range []string{mcp.LatestProtocol, "2025-03-26"} {
		t.Run(v, func(t *testing.T) {
			c := mcptest.NewClient(t, fixture(), mcp.WithProtocolVersion(v))
			if c.Info().Protocol != v {
				t.Fatalf("protocol = %s", c.Info().Protocol)
			}
			exercise(t, c)
		})
	}
}

func TestExec(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "MCP_TEST_SERVER=1")
	c, err := mcp.Exec(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	exercise(t, c)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
		t.Fatal("Close did not wait for the server process")
	}
}
