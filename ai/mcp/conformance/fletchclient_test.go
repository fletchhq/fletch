package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestFletchClientAgainstSDKServer runs the ai/mcp client against an
// official go-sdk server: over stdio (a real process), a stateful
// Streamable HTTP handler, which refuses 2026-07-28 so the client falls
// back to initialize, and a stateless one, which takes it.
func TestFletchClientAgainstSDKServer(t *testing.T) {
	type transport struct {
		dial func(ctx context.Context, t *testing.T, opts ...mcp.ClientOption) (*mcp.Client, error)
		// latest is the revision a 2026-07-28 client ends up with.
		latest string
	}
	httpDial := func(stateless bool) func(ctx context.Context, t *testing.T, opts ...mcp.ClientOption) (*mcp.Client, error) {
		return func(ctx context.Context, t *testing.T, opts ...mcp.ClientOption) (*mcp.Client, error) {
			t.Helper()
			s := sdkServer()
			h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, &sdk.StreamableHTTPOptions{Stateless: stateless})
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)
			return mcp.Dial(ctx, srv.URL, opts...)
		}
	}
	transports := map[string]transport{
		"stdio": {latest: mcp.LatestProtocol, dial: func(ctx context.Context, _ *testing.T, opts ...mcp.ClientOption) (*mcp.Client, error) {
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), "CONFORMANCE_SERVE=sdk")
			return mcp.Exec(ctx, cmd, opts...)
		}},
		"http-stateful":  {latest: "2025-11-25", dial: httpDial(false)},
		"http-stateless": {latest: mcp.LatestProtocol, dial: httpDial(true)},
	}
	for name, tr := range transports {
		for _, v := range mcp.SupportedProtocols() {
			t.Run(name+"/"+v, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				c, err := tr.dial(ctx, t, mcp.WithProtocolVersion(v), mcp.WithClientInfo("fletch-conformance", "1.0.0"))
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				want := v
				if v == mcp.LatestProtocol {
					want = tr.latest
				}
				if info := c.Info(); info.Protocol != want || info.Name != "sdk-conformance" {
					t.Fatalf("info = %+v, want protocol %s", info, want)
				}
				checkFletchClient(ctx, t, c)
			})
		}
	}
}

func checkFletchClient(ctx context.Context, t *testing.T, c *mcp.Client) {
	t.Helper()
	tools, err := c.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*mcp.RemoteTool{}
	for _, tl := range tools {
		byName[tl.Name()] = tl
	}
	add, fail := byName["add"], byName["fail"]
	if len(tools) != 2 || add == nil || fail == nil || !add.ReadOnly() || add.OutputSchema() == nil || !strings.Contains(string(add.InputSchema()), `"a"`) {
		t.Fatalf("tools: %+v", tools)
	}
	out, err := add.Call(ctx, json.RawMessage(`{"a":20,"b":22}`))
	if err != nil || string(out) != `{"sum":42}` {
		t.Fatalf("add: %s %v", out, err)
	}
	var te *mcp.ToolError
	if _, err := fail.Call(ctx, json.RawMessage(`{}`)); !errors.As(err, &te) || !strings.Contains(te.Message, "nope") {
		t.Fatalf("fail: %v", err)
	}
	var re *mcp.RPCError
	if _, err := c.CallTool(ctx, "missing", nil); !errors.As(err, &re) {
		t.Fatalf("unknown tool: %v", err)
	}

	resources, err := c.Resources(ctx)
	if err != nil || len(resources) != 1 || resources[0].URI != "conf://readme" {
		t.Fatalf("resources: %+v %v", resources, err)
	}
	if b, err := resources[0].Read(ctx); err != nil || string(b) != readme {
		t.Fatalf("read: %q %v", b, err)
	}
	templates, err := c.ResourceTemplates(ctx)
	if err != nil || len(templates) != 1 {
		t.Fatalf("templates: %+v %v", templates, err)
	}
	if b, err := templates[0].Read(ctx, map[string]string{"id": "7"}); err != nil || string(b) != `{"id":"7"}` {
		t.Fatalf("template read: %q %v", b, err)
	}
	prompts, err := c.Prompts(ctx)
	if err != nil || len(prompts) != 1 || prompts[0].Name != "greet" || !prompts[0].Args[0].Required {
		t.Fatalf("prompts: %+v %v", prompts, err)
	}
	msgs, err := prompts[0].Get(ctx, map[string]string{"name": "Grace"})
	if err != nil || len(msgs) != 1 || msgs[0].Text != "Hello, Grace" {
		t.Fatalf("prompt: %+v %v", msgs, err)
	}
}
