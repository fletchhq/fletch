package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The same tools, resources, and prompts exist on both servers, so one set
// of expectations checks either client against either server.

type addIn struct {
	A int `json:"a"`
	B int `json:"b"`
}

type addOut struct {
	Sum int `json:"sum"`
}

type itemOut struct {
	ID string `json:"id"`
}

const readme = "Conformance fixture.\n"

func fletchServer() *mcp.Server {
	add := ai.NewTool("add", "Add two integers", func(_ context.Context, in addIn) (addOut, error) {
		return addOut{Sum: in.A + in.B}, nil
	}, ai.ReadOnly())
	fail := ai.NewTool("fail", "Always fails", func(context.Context, struct{}) (addOut, error) {
		return addOut{}, errors.New("nope")
	})
	return mcp.NewServer("fletch-conformance", "1.0.0",
		mcp.WithTools(add, fail),
		mcp.WithResources(mcp.Resource{URI: "conf://readme", Name: "readme", MIMEType: "text/plain",
			Read: func(context.Context) ([]byte, error) { return []byte(readme), nil }}),
		mcp.WithResourceTemplates(mcp.ResourceTemplate{URITemplate: "conf://items/{id}", Name: "item", MIMEType: "application/json",
			Read: func(_ context.Context, vars map[string]string) ([]byte, error) {
				return json.Marshal(itemOut{ID: vars["id"]})
			}}),
		mcp.WithPrompts(mcp.Prompt{Name: "greet", Description: "Greet someone", Args: []mcp.PromptArg{{Name: "name", Required: true}},
			Get: func(_ context.Context, args map[string]string) ([]mcp.PromptMessage, error) {
				return []mcp.PromptMessage{{Role: "user", Text: "Hello, " + args["name"]}}, nil
			}}),
	)
}

func sdkServer() *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "sdk-conformance", Version: "1.0.0"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "add", Description: "Add two integers", Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *sdk.CallToolRequest, in addIn) (*sdk.CallToolResult, addOut, error) {
			return nil, addOut{Sum: in.A + in.B}, nil
		})
	sdk.AddTool(s, &sdk.Tool{Name: "fail", Description: "Always fails"},
		func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, addOut, error) {
			return nil, addOut{}, errors.New("nope")
		})
	s.AddResource(&sdk.Resource{URI: "conf://readme", Name: "readme", MIMEType: "text/plain"},
		func(_ context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: req.Params.URI, MIMEType: "text/plain", Text: readme}}}, nil
		})
	s.AddResourceTemplate(&sdk.ResourceTemplate{URITemplate: "conf://items/{id}", Name: "item", MIMEType: "application/json"},
		func(_ context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			id := req.Params.URI[len("conf://items/"):]
			b, _ := json.Marshal(itemOut{ID: id})
			return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: req.Params.URI, MIMEType: "application/json", Text: string(b)}}}, nil
		})
	s.AddPrompt(&sdk.Prompt{Name: "greet", Description: "Greet someone", Arguments: []*sdk.PromptArgument{{Name: "name", Required: true}}},
		func(_ context.Context, req *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
			return &sdk.GetPromptResult{Messages: []*sdk.PromptMessage{{Role: "user", Content: &sdk.TextContent{Text: "Hello, " + req.Params.Arguments["name"]}}}}, nil
		})
	return s
}

// TestMain doubles as the stdio server process of either fixture.
func TestMain(m *testing.M) {
	switch os.Getenv("CONFORMANCE_SERVE") {
	case "fletch":
		if err := fletchServer().ServeStdio(context.Background(), os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "sdk":
		if err := sdkServer().Run(context.Background(), &sdk.StdioTransport{}); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}
