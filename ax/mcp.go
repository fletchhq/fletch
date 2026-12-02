package ax

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
)

// MCPProtocolVersion is the MCP revision the server speaks.
const MCPProtocolVersion = "2025-06-18"

// CallFunc runs one tool with its raw arguments object and returns the
// result as JSON. A *ToolError is reported to the client as a tool error.
type CallFunc func(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, error)

// MCPServer is a stdio MCP server over newline-delimited JSON-RPC 2.0. It
// answers initialize, ping, tools/list, and tools/call.
type MCPServer struct {
	Name    string
	Version string
	Tools   []Tool
	Call    CallFunc
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
)

// MCPTool is one entry of a tools/list result.
type MCPTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations *mcpAnnotations `json:"annotations,omitempty"`
}

type mcpAnnotations struct {
	ReadOnlyHint bool `json:"readOnlyHint"`
}

// ListTools renders the tools/list result.
func (s *MCPServer) ListTools() map[string][]MCPTool {
	out := make([]MCPTool, 0, len(s.Tools))
	for _, t := range s.Tools {
		desc := t.Summary
		if t.Needs == Runtime {
			desc += " (needs fletch dev)"
		}
		mt := MCPTool{Name: t.Name, Description: desc, InputSchema: t.Input}
		if t.ReadOnly {
			mt.Annotations = &mcpAnnotations{ReadOnlyHint: true}
		}
		out = append(out, mt)
	}
	return map[string][]MCPTool{"tools": out}
}

// Serve reads requests from r and writes responses to w until r ends or
// ctx is done. Requests are answered in order.
func (s *MCPServer) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		resp, ok := s.handle(ctx, line)
		if !ok {
			continue
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

// handle answers one message; ok is false for notifications.
func (s *MCPServer) handle(ctx context.Context, line []byte) (rpcResponse, bool) {
	if !json.Valid(line) {
		return errorResponse(json.RawMessage("null"), rpcParseError, "parse error"), true
	}
	var req rpcRequest
	if line[0] != '{' || json.Unmarshal(line, &req) != nil {
		return errorResponse(json.RawMessage("null"), rpcInvalidRequest, "invalid request"), true
	}
	if !validID(req.ID) {
		return errorResponse(json.RawMessage("null"), rpcInvalidRequest, "invalid request: id must be a string, a number, or null"), true
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		if len(req.ID) == 0 {
			req.ID = json.RawMessage("null")
		}
		return errorResponse(req.ID, rpcInvalidRequest, "invalid request"), true
	}
	if len(req.ID) == 0 {
		return rpcResponse{}, false
	}
	switch req.Method {
	case "initialize":
		return result(req.ID, map[string]any{
			"protocolVersion": negotiate(req.Params),
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": s.Name, "version": s.Version},
		}), true
	case "ping":
		return result(req.ID, map[string]any{}), true
	case "tools/list":
		return result(req.ID, s.ListTools()), true
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return errorResponse(req.ID, rpcInvalidParams, "tools/call needs a tool name"), true
		}
		if !s.has(p.Name) {
			return errorResponse(req.ID, rpcInvalidParams, "unknown tool "+p.Name), true
		}
		if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
			p.Arguments = json.RawMessage("{}")
		}
		return result(req.ID, s.call(ctx, p.Name, p.Arguments)), true
	}
	return errorResponse(req.ID, rpcMethodNotFound, "method not found: "+req.Method), true
}

// validID reports whether a request id is absent, a string, a number, or
// null, the only kinds JSON-RPC 2.0 allows.
func validID(id json.RawMessage) bool {
	if len(id) == 0 {
		return true
	}
	switch id[0] {
	case '"', 'n', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	}
	return false
}

func (s *MCPServer) has(name string) bool {
	for _, t := range s.Tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

func (s *MCPServer) call(ctx context.Context, name string, args json.RawMessage) toolResult {
	out, err := s.Call(ctx, name, args)
	if err != nil {
		var te *ToolError
		if !errors.As(err, &te) {
			te = &ToolError{Code: "tool_failed", Message: err.Error()}
		}
		b, _ := json.Marshal(map[string]*ToolError{"error": te})
		return toolResult{Content: []toolContent{{Type: "text", Text: string(b)}}, IsError: true}
	}
	return toolResult{Content: []toolContent{{Type: "text", Text: string(out)}}}
}

func negotiate(params json.RawMessage) string {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(params, &p) == nil && p.ProtocolVersion != "" && p.ProtocolVersion <= MCPProtocolVersion {
		return p.ProtocolVersion
	}
	return MCPProtocolVersion
}

func result(id json.RawMessage, v any) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Result: v}
}

func errorResponse(id json.RawMessage, code int, msg string) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}
