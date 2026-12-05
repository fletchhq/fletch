package conformance_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// versions are the revisions the go-sdk client asks for; "" is its default,
// 2026-07-28.
var versions = []string{"", "2025-11-25", "2025-06-18", "2025-03-26"}

func wantVersion(v string) string {
	if v == "" {
		return "2026-07-28"
	}
	return v
}

// TestSDKClientAgainstFletchServer runs the official client against an
// ai/mcp server over stdio (a real process) and Streamable HTTP.
func TestSDKClientAgainstFletchServer(t *testing.T) {
	transports := map[string]func(t *testing.T) sdk.Transport{
		"stdio": func(*testing.T) sdk.Transport {
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), "CONFORMANCE_SERVE=fletch")
			return &sdk.CommandTransport{Command: cmd}
		},
		"http": func(t *testing.T) sdk.Transport {
			t.Helper()
			srv := httptest.NewServer(fletchServer().Handler())
			t.Cleanup(srv.Close)
			return &sdk.StreamableClientTransport{Endpoint: srv.URL, MaxRetries: -1}
		},
	}
	for name, transport := range transports {
		for _, v := range versions {
			t.Run(name+"/"+wantVersion(v), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				client := sdk.NewClient(&sdk.Implementation{Name: "sdk-client", Version: "1.0.0"}, nil)
				cs, err := client.Connect(ctx, transport(t), &sdk.ClientSessionOptions{ProtocolVersion: v})
				if err != nil {
					t.Fatal(err)
				}
				defer cs.Close()
				init := cs.InitializeResult()
				if init.ProtocolVersion != wantVersion(v) || init.ServerInfo == nil || init.ServerInfo.Name != "fletch-conformance" {
					t.Fatalf("negotiated %q with %+v", init.ProtocolVersion, init.ServerInfo)
				}
				checkSDKSession(ctx, t, cs)
			})
		}
	}
}

func checkSDKSession(ctx context.Context, t *testing.T, cs *sdk.ClientSession) {
	t.Helper()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 2 || tools.Tools[0].Name != "add" || tools.Tools[0].Annotations == nil || !tools.Tools[0].Annotations.ReadOnlyHint || tools.Tools[0].OutputSchema == nil {
		b, _ := json.Marshal(tools.Tools)
		t.Fatalf("tools/list: %s", b)
	}

	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "add", Arguments: map[string]any{"a": 2, "b": 3}})
	if err != nil {
		t.Fatal(err)
	}
	structured, _ := json.Marshal(res.StructuredContent)
	if res.IsError || string(structured) != `{"sum":5}` || textOf(res.Content) != `{"sum":5}` {
		t.Fatalf("add: %+v %s", res, structured)
	}
	res, err = cs.CallTool(ctx, &sdk.CallToolParams{Name: "fail", Arguments: map[string]any{}})
	if err != nil || !res.IsError || !strings.Contains(textOf(res.Content), "nope") {
		t.Fatalf("fail: %+v %v", res, err)
	}
	if _, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "missing", Arguments: map[string]any{}}); err == nil || !strings.Contains(err.Error(), "unknown tool missing") {
		t.Fatalf("unknown tool: %v", err)
	}

	resources, err := cs.ListResources(ctx, nil)
	if err != nil || len(resources.Resources) != 1 || resources.Resources[0].URI != "conf://readme" {
		t.Fatalf("resources/list: %+v %v", resources, err)
	}
	read, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: "conf://readme"})
	if err != nil || len(read.Contents) != 1 || read.Contents[0].Text != readme || read.Contents[0].MIMEType != "text/plain" {
		t.Fatalf("resources/read: %+v %v", read, err)
	}
	templates, err := cs.ListResourceTemplates(ctx, nil)
	if err != nil || len(templates.ResourceTemplates) != 1 || templates.ResourceTemplates[0].URITemplate != "conf://items/{id}" {
		t.Fatalf("resources/templates/list: %+v %v", templates, err)
	}
	read, err = cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: "conf://items/42"})
	if err != nil || len(read.Contents) != 1 || read.Contents[0].Text != `{"id":"42"}` {
		t.Fatalf("template read: %+v %v", read, err)
	}
	if _, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: "conf://nothing"}); err == nil {
		t.Fatal("reading a missing resource succeeded")
	}

	prompts, err := cs.ListPrompts(ctx, nil)
	if err != nil || len(prompts.Prompts) != 1 || prompts.Prompts[0].Name != "greet" || !prompts.Prompts[0].Arguments[0].Required {
		t.Fatalf("prompts/list: %+v %v", prompts, err)
	}
	got, err := cs.GetPrompt(ctx, &sdk.GetPromptParams{Name: "greet", Arguments: map[string]string{"name": "Ada"}})
	if err != nil || len(got.Messages) != 1 || got.Messages[0].Role != "user" || got.Messages[0].Content.(*sdk.TextContent).Text != "Hello, Ada" {
		t.Fatalf("prompts/get: %+v %v", got, err)
	}
	if _, err := cs.GetPrompt(ctx, &sdk.GetPromptParams{Name: "greet"}); err == nil {
		t.Fatal("prompts/get without a required argument succeeded")
	}
}

func textOf(content []sdk.Content) string {
	var parts []string
	for _, c := range content {
		if tc, ok := c.(*sdk.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}
