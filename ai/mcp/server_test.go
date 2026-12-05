package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai/mcp"
	"github.com/fletchhq/fletch/ai/mcp/mcptest"
)

type tool struct {
	name, desc string
	schema     string
	out        string
	readOnly   *bool
	authErr    error
	fn         func(ctx context.Context, args json.RawMessage) (json.RawMessage, error)
}

func (t *tool) Name() string                 { return t.name }
func (t *tool) Description() string          { return t.desc }
func (t *tool) InputSchema() json.RawMessage { return json.RawMessage(t.schema) }
func (t *tool) Call(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	return t.fn(ctx, args)
}

type annotatedTool struct{ *tool }

func (t annotatedTool) ReadOnly() bool    { return *t.readOnly }
func (t annotatedTool) Destructive() bool { return !*t.readOnly }

type outputTool struct{ *tool }

func (t outputTool) OutputSchema() json.RawMessage { return json.RawMessage(t.out) }

type authTool struct{ *tool }

func (t authTool) Authorize(context.Context) error { return t.authErr }

func ptr[T any](v T) *T { return &v }

func echo() *tool {
	return &tool{name: "echo", desc: "Echo the arguments", schema: `{"type":"object","properties":{"text":{"type":"string"}}}`,
		fn: func(_ context.Context, args json.RawMessage) (json.RawMessage, error) { return args, nil }}
}

func fixture(opts ...mcp.ServerOption) *mcp.Server {
	weather := &tool{name: "weather", desc: "Weather for a city", schema: `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`,
		out: `{"type":"object","properties":{"temp":{"type":"number"}}}`,
		fn: func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
			var in struct{ City string }
			_ = json.Unmarshal(args, &in)
			if in.City == "" {
				return nil, errors.New("city is required")
			}
			return json.RawMessage(`{"city":"` + in.City + `","temp":21.5}`), nil
		}}
	refund := &tool{name: "refund", desc: "Refund an order", schema: `{"type":"object"}`, readOnly: ptr(false),
		fn: func(context.Context, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`"refunded"`), nil
		}}
	lookup := &tool{name: "lookup", desc: "Read-only lookup", readOnly: ptr(true),
		fn: func(context.Context, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`[1,2]`), nil }}
	boom := &tool{name: "boom", desc: "Panics", schema: `{"type":"object"}`,
		fn: func(context.Context, json.RawMessage) (json.RawMessage, error) { panic("kaboom") }}
	locked := &tool{name: "locked", desc: "Needs admin", schema: `{"type":"object"}`, authErr: errors.New("admins only"),
		fn: func(context.Context, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`"secret"`), nil
		}}
	base := []mcp.ServerOption{
		mcp.WithTools(echo(), outputTool{weather}, annotatedTool{refund}, annotatedTool{lookup}, boom, authTool{locked}),
		mcp.WithResources(
			mcp.Resource{URI: "docs://guide", Name: "guide", Description: "The guide", MIMEType: "text/markdown",
				Read: func(context.Context) ([]byte, error) { return []byte("# Guide\n\nHello."), nil }},
			mcp.Resource{URI: "docs://logo", Name: "logo", MIMEType: "image/png",
				Read: func(context.Context) ([]byte, error) { return []byte{0x89, 'P', 'N', 'G'}, nil }},
		),
		mcp.WithResourceTemplates(mcp.ResourceTemplate{URITemplate: "orders://{id}/lines/{+rest}", Name: "order", MIMEType: "application/json",
			Read: func(_ context.Context, vars map[string]string) ([]byte, error) {
				if vars["id"] == "404" {
					return nil, mcp.ErrNotFound
				}
				b, _ := json.Marshal(vars)
				return b, nil
			}}),
		mcp.WithPrompts(mcp.Prompt{Name: "review", Description: "Review code", Args: []mcp.PromptArg{{Name: "lang", Required: true}, {Name: "style"}},
			Get: func(_ context.Context, args map[string]string) ([]mcp.PromptMessage, error) {
				return []mcp.PromptMessage{{Role: "user", Text: "Review this " + args["lang"] + " code" + args["style"]}}, nil
			}}),
	}
	return mcp.NewServer("fixture", "1.2.3", append(base, opts...)...)
}

func TestToolCalls(t *testing.T) {
	srv := fixture()
	mcptest.Call(srv, "echo", map[string]string{"text": "hi"}).AssertOK(t).AssertJSON(t, `{"text":"hi"}`)
	mcptest.Call(srv, "echo", nil).AssertOK(t).AssertJSON(t, `{}`)
	r := mcptest.Call(srv, "weather", map[string]string{"city": "Denver"}).AssertOK(t).AssertContains(t, `"temp":21.5`)
	if string(r.Result.Structured) != `{"city":"Denver","temp":21.5}` {
		t.Errorf("structuredContent = %s", r.Result.Structured)
	}
	mcptest.Call(srv, "weather", map[string]string{}).AssertToolError(t).AssertContains(t, "city is required")
	mcptest.Call(srv, "boom", nil).AssertToolError(t).AssertContains(t, "tool boom panicked: kaboom")
	mcptest.Call(srv, "locked", nil).AssertToolError(t).AssertContains(t, "admins only")
	mcptest.Call(srv, "nope", nil).AssertRPCError(t, mcp.CodeInvalidParams)
	if r := mcptest.Call(srv, "lookup", nil).AssertOK(t); r.Result.Structured != nil {
		t.Errorf("a tool without an output schema got structuredContent %s", r.Result.Structured)
	}
}

func TestResourcesAndPrompts(t *testing.T) {
	srv := fixture()
	mcptest.ReadResource(srv, "docs://guide").AssertOK(t).AssertContains(t, "Hello.")
	if r := mcptest.ReadResource(srv, "docs://logo").AssertOK(t); r.Contents[0].Blob != "iVBORw==" || r.Contents[0].Text != "" {
		t.Errorf("binary resource = %+v", r.Contents[0])
	}
	mcptest.ReadResource(srv, "orders://7/lines/a/b%20c").AssertOK(t).AssertContains(t, `"rest":"a/b c"`).AssertContains(t, `"id":"7"`)
	mcptest.ReadResource(srv, "orders://7/8/lines/x").AssertRPCError(t, mcp.CodeInvalidParams)
	mcptest.ReadResource(srv, "orders://404/lines/x").AssertRPCError(t, mcp.CodeInvalidParams)
	mcptest.ReadResource(srv, "docs://missing").AssertRPCError(t, mcp.CodeInvalidParams)

	mcptest.GetPrompt(srv, "review", map[string]string{"lang": "Go"}).AssertOK(t).AssertContains(t, "Review this Go code")
	mcptest.GetPrompt(srv, "review", nil).AssertRPCError(t, mcp.CodeInvalidParams)
	mcptest.GetPrompt(srv, "nope", nil).AssertRPCError(t, mcp.CodeInvalidParams)
}

func TestVisible(t *testing.T) {
	type key struct{}
	srv := fixture(mcp.WithVisible(func(ctx context.Context, name string) bool {
		admin, _ := ctx.Value(key{}).(bool)
		return admin || (name != "refund" && name != "guide" && name != "review")
	}))
	mcptest.Call(srv, "refund", nil).AssertRPCError(t, mcp.CodeInvalidParams)
	mcptest.ReadResource(srv, "docs://guide").AssertRPCError(t, mcp.CodeInvalidParams)
	mcptest.GetPrompt(srv, "review", map[string]string{"lang": "Go"}).AssertRPCError(t, mcp.CodeInvalidParams)

	list := func(ctx context.Context) string {
		return string(srv.Handle(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	}
	if strings.Contains(list(context.Background()), `"refund"`) {
		t.Error("hidden tool listed")
	}
	if !strings.Contains(list(context.WithValue(context.Background(), key{}, true)), `"refund"`) {
		t.Error("tool hidden from an admin")
	}
}

func TestNewServerRejectsDuplicates(t *testing.T) {
	for name, opts := range map[string][]mcp.ServerOption{
		"tool":      {mcp.WithTools(echo(), echo())},
		"protected": {mcp.WithProtectedResource(mcp.ResourceMetadata{Resource: "https://x/mcp"})},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("NewServer did not panic")
				}
			}()
			mcp.NewServer("x", "1", opts...)
		})
	}
}

func TestTranscripts(t *testing.T) {
	for _, name := range []string{"legacy", "modern", "errors"} {
		t.Run(name, func(t *testing.T) {
			mcptest.Transcript(t, fixture(), "testdata/"+name+".jsonl")
		})
	}
}

func TestOutputSchemaMustBeAnObject(t *testing.T) {
	scalar := outputTool{&tool{name: "count", desc: "Count", schema: `{"type":"object"}`, out: `{"type":"integer"}`,
		fn: func(context.Context, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`3`), nil }}}
	srv := mcp.NewServer("x", "1", mcp.WithTools(scalar))
	if list := string(srv.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))); strings.Contains(list, "outputSchema") {
		t.Errorf("a non-object output schema was listed: %s", list)
	}
	if r := mcptest.Call(srv, "count", nil).AssertOK(t).AssertJSON(t, `3`); r.Result.Structured != nil {
		t.Errorf("structuredContent = %s", r.Result.Structured)
	}
}

func TestUndeclaredCapabilities(t *testing.T) {
	srv := mcp.NewServer("tools-only", "1", mcp.WithTools(echo()))
	for _, method := range []string{"resources/list", "resources/templates/list", "resources/read", "prompts/list", "prompts/get"} {
		out := string(srv.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{"uri":"x://y","name":"p"}}`)))
		if !strings.Contains(out, `"code":-32601`) {
			t.Errorf("%s: %s", method, out)
		}
	}
	if out := string(srv.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))); !strings.Contains(out, `"capabilities":{"tools":{}}`) {
		t.Errorf("initialize: %s", out)
	}
}
