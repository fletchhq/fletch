package conformance_test

import (
	"context"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/mcp"
	"github.com/fletchhq/fletch/ai/mcp/mcptest"
)

// ai and ai/mcp share the tool method set without importing each other.
var (
	_ ai.Tool              = (*mcp.RemoteTool)(nil)
	_ ai.ToolOutputSchema  = (*mcp.RemoteTool)(nil)
	_ ai.ToolAnnotated     = (*mcp.RemoteTool)(nil)
	_ mcp.ToolHandler      = (ai.Tool)(nil)
	_ mcp.ToolHandler      = (*ai.TypedTool[addIn, addOut])(nil)
	_ mcp.ToolOutputSchema = (*ai.TypedTool[addIn, addOut])(nil)
	_ mcp.ToolAnnotated    = (*ai.TypedTool[addIn, addOut])(nil)
)

// TestStructuralInterop: an ai.NewTool goes straight into mcp.WithTools, and
// the client's RemoteTools go straight into ai.WithTools.
func TestStructuralInterop(t *testing.T) {
	srv := fletchServer()
	mcptest.Call(srv, "add", addIn{A: 2, B: 40}).AssertOK(t).AssertJSON(t, `{"sum":42}`)
	mcptest.Call(srv, "fail", nil).AssertToolError(t).AssertContains(t, "nope")

	c := mcptest.NewClient(t, srv)
	remote, err := c.Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tools := make([]ai.Tool, len(remote))
	for i, r := range remote {
		tools[i] = r
	}
	_ = ai.WithTools(tools...)
	set, err := ai.Tools(tools...)
	if err != nil {
		t.Fatal(err)
	}
	add, ok := set.Lookup("add")
	if !ok {
		t.Fatal("add missing from the ai toolset")
	}
	if out, err := add.Call(context.Background(), []byte(`{"a":1,"b":2}`)); err != nil || string(out) != `{"sum":3}` {
		t.Fatalf("add through ai.Tool: %s %v", out, err)
	}
	if a, ok := add.(ai.ToolAnnotated); !ok || !a.ReadOnly() {
		t.Fatal("ReadOnly annotation lost across the wire")
	}
}
