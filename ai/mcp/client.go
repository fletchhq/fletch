package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
)

// Client is a connection to one MCP server. Its methods are safe for
// concurrent use.
type Client struct {
	t    transport
	cfg  clientConfig
	info ServerInfo
	ids  atomic.Int64
}

// ServerInfo is what the server said about itself when the client
// connected.
type ServerInfo struct {
	Name    string
	Version string
	// Protocol is the negotiated revision.
	Protocol     string
	Capabilities json.RawMessage
}

// ClientOption configures Dial and Exec.
type ClientOption func(*clientConfig)

type clientConfig struct {
	bearer     func(ctx context.Context) (string, error)
	httpClient *http.Client
	name       string
	version    string
	protocol   string
}

// WithBearer sends "Authorization: Bearer <token>" on every HTTP request,
// with the token fn returns for the request's context, so a server can
// forward each user's own token.
func WithBearer(fn func(ctx context.Context) (string, error)) ClientOption {
	return func(c *clientConfig) { c.bearer = fn }
}

// WithHTTPClient sets the HTTP client of Dial; the default is
// http.DefaultClient.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *clientConfig) { c.httpClient = hc }
}

// WithClientInfo sets the name and version the client reports.
func WithClientInfo(name, version string) ClientOption {
	return func(c *clientConfig) { c.name, c.version = name, version }
}

// WithProtocolVersion sets the revision the client asks for first; the
// default is LatestProtocol. A 2025-xx revision skips server/discover.
func WithProtocolVersion(v string) ClientOption {
	return func(c *clientConfig) { c.protocol = v }
}

// transport sends one message. For a request it returns the response.
type transport interface {
	send(ctx context.Context, m *message, h sendHeaders) (*message, error)
	close() error
}

// sendHeaders are the Streamable HTTP headers of one message.
type sendHeaders struct {
	protocol string
	method   string
	name     string
}

func newClient(ctx context.Context, t transport, opts []ClientOption) (*Client, error) {
	c := &Client{t: t, cfg: newConfig(opts)}
	if !slices.Contains(supportedProtocols, c.cfg.protocol) {
		_ = t.close()
		return nil, fmt.Errorf("mcp: unsupported protocol version %q", c.cfg.protocol)
	}
	if err := c.connect(ctx); err != nil {
		_ = t.close()
		return nil, err
	}
	return c, nil
}

// connect tries server/discover for a 2026-07-28 client and falls back to
// initialize on any answer but a cancellation or an auth refusal.
func (c *Client) connect(ctx context.Context) error {
	want := c.cfg.protocol
	if stateless(want) {
		c.info.Protocol = want
		raw, err := c.request(ctx, "server/discover", map[string]any{})
		if err == nil {
			var res struct {
				SupportedVersions []string                   `json:"supportedVersions"`
				Capabilities      json.RawMessage            `json:"capabilities"`
				Meta              map[string]json.RawMessage `json:"_meta"`
			}
			if json.Unmarshal(raw, &res) == nil && slices.Contains(res.SupportedVersions, want) {
				var si struct{ Name, Version string }
				_ = json.Unmarshal(res.Meta[metaServerInfo], &si)
				c.info = ServerInfo{Name: si.Name, Version: si.Version, Protocol: want, Capabilities: res.Capabilities}
				return nil
			}
		}
		var he *HTTPError
		if ctx.Err() != nil || (errors.As(err, &he) && (he.StatusCode == http.StatusUnauthorized || he.StatusCode == http.StatusForbidden)) {
			return err
		}
		want = latestLegacyProtocol
	}
	c.info.Protocol = ""
	raw, err := c.request(ctx, "initialize", map[string]any{
		"protocolVersion": want,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": c.cfg.name, "version": c.cfg.version},
	})
	if err != nil {
		return err
	}
	var res struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Capabilities    json.RawMessage `json:"capabilities"`
		ServerInfo      struct {
			Name, Version string
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("mcp: initialize result: %w", err)
	}
	if !slices.Contains(supportedProtocols, res.ProtocolVersion) || stateless(res.ProtocolVersion) {
		return fmt.Errorf("mcp: server chose unsupported protocol version %q", res.ProtocolVersion)
	}
	c.info = ServerInfo{Name: res.ServerInfo.Name, Version: res.ServerInfo.Version, Protocol: res.ProtocolVersion, Capabilities: res.Capabilities}
	return c.notify(ctx, "notifications/initialized")
}

// Info reports the server's name and version and the negotiated revision.
func (c *Client) Info() ServerInfo { return c.info }

// Close ends the session and releases the transport: a DELETE for an HTTP
// session, or closing stdin and waiting for an Exec'd process.
func (c *Client) Close() error { return c.t.close() }

func (c *Client) headers(method string, params map[string]any) sendHeaders {
	h := sendHeaders{protocol: c.info.Protocol}
	if stateless(h.protocol) {
		h.method = method
		switch method {
		case "tools/call", "prompts/get":
			h.name, _ = params["name"].(string)
		case "resources/read":
			h.name, _ = params["uri"].(string)
		}
	}
	return h
}

// request sends a call and returns its result. Under 2026-07-28 it adds
// the _meta triple to params.
func (c *Client) request(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	h := c.headers(method, params)
	if stateless(c.info.Protocol) {
		params["_meta"] = map[string]any{
			metaProtocolVersion:    c.info.Protocol,
			metaClientInfo:         map[string]string{"name": c.cfg.name, "version": c.cfg.version},
			metaClientCapabilities: map[string]any{},
		}
	}
	p, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id := json.RawMessage(strconv.FormatInt(c.ids.Add(1), 10))
	resp, err := c.t.send(ctx, &message{JSONRPC: "2.0", ID: id, Method: method, Params: p}, h)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	return resp.Result, nil
}

func (c *Client) notify(ctx context.Context, method string) error {
	_, err := c.t.send(ctx, &message{JSONRPC: "2.0", Method: method}, sendHeaders{protocol: c.info.Protocol})
	return err
}

// paginate calls a list method until it has every page.
func paginate[T any](ctx context.Context, c *Client, method, field string) ([]T, error) {
	var all []T
	cursor := ""
	for range 1000 {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.request(ctx, method, params)
		if err != nil {
			return nil, err
		}
		var page map[string]json.RawMessage
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("mcp: %s result: %w", method, err)
		}
		var items []T
		if err := json.Unmarshal(page[field], &items); err != nil && page[field] != nil {
			return nil, fmt.Errorf("mcp: %s result: %w", method, err)
		}
		all = append(all, items...)
		cursor = ""
		_ = json.Unmarshal(page["nextCursor"], &cursor)
		if cursor == "" {
			return all, nil
		}
	}
	return nil, fmt.Errorf("mcp: %s: too many pages", method)
}

// RemoteTool is a tool of a connected server. It has the method set of
// ai.Tool, ai.ToolOutputSchema, and ai.ToolAnnotated, so it can be given to
// a model directly.
type RemoteTool struct {
	c            *Client
	name         string
	description  string
	inputSchema  json.RawMessage
	outputSchema json.RawMessage
	readOnly     bool
	destructive  bool
}

// Name is the tool's name.
func (t *RemoteTool) Name() string { return t.name }

// Description is the tool's description.
func (t *RemoteTool) Description() string { return t.description }

// InputSchema is the JSON Schema of the tool's arguments.
func (t *RemoteTool) InputSchema() json.RawMessage { return t.inputSchema }

// OutputSchema is the JSON Schema of the tool's result, or nil.
func (t *RemoteTool) OutputSchema() json.RawMessage { return t.outputSchema }

// ReadOnly reports the server's readOnlyHint.
func (t *RemoteTool) ReadOnly() bool { return t.readOnly }

// Destructive reports the server's destructiveHint; per the specification
// it defaults to true for a tool that is not read-only.
func (t *RemoteTool) Destructive() bool { return t.destructive }

// Call calls the tool. It returns the structured result when there is one,
// else the text content: as is when it is JSON, else as a JSON string. A
// tool error is a *ToolError.
func (t *RemoteTool) Call(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	res, err := t.c.CallTool(ctx, t.name, args)
	if err != nil {
		return nil, err
	}
	text := res.Text()
	if res.IsError {
		return nil, &ToolError{Tool: t.name, Message: text}
	}
	if len(res.Structured) > 0 {
		return res.Structured, nil
	}
	if json.Valid([]byte(text)) && strings.TrimSpace(text) != "" {
		return json.RawMessage(text), nil
	}
	return json.Marshal(text)
}

// ToolError is a remote tool's error result.
type ToolError struct {
	Tool    string
	Message string
}

func (e *ToolError) Error() string { return "mcp: tool " + e.Tool + ": " + e.Message }

// Text joins the text items of the result.
func (r *CallResult) Text() string {
	var parts []string
	for _, c := range r.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Tools lists the server's tools.
func (c *Client) Tools(ctx context.Context) ([]*RemoteTool, error) {
	type wire struct {
		Name         string          `json:"name"`
		Description  string          `json:"description"`
		InputSchema  json.RawMessage `json:"inputSchema"`
		OutputSchema json.RawMessage `json:"outputSchema"`
		Annotations  *struct {
			ReadOnlyHint    bool  `json:"readOnlyHint"`
			DestructiveHint *bool `json:"destructiveHint"`
		} `json:"annotations"`
	}
	items, err := paginate[wire](ctx, c, "tools/list", "tools")
	if err != nil {
		return nil, err
	}
	out := make([]*RemoteTool, len(items))
	for i, w := range items {
		t := &RemoteTool{c: c, name: w.Name, description: w.Description, inputSchema: w.InputSchema, outputSchema: w.OutputSchema, destructive: true}
		if a := w.Annotations; a != nil {
			t.readOnly = a.ReadOnlyHint
			if a.DestructiveHint != nil {
				t.destructive = *a.DestructiveHint
			}
		}
		if t.readOnly {
			t.destructive = false
		}
		out[i] = t
	}
	return out, nil
}

// CallTool calls a tool by name and returns the whole result.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (*CallResult, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	raw, err := c.request(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return nil, err
	}
	var res CallResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("mcp: tools/call result: %w", err)
	}
	return &res, nil
}

type resourceWire struct {
	URI         string `json:"uri"`
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MIMEType    string `json:"mimeType"`
}

// Resources lists the server's resources. Each Read reads through the
// client, so they can be served again by a local Server.
func (c *Client) Resources(ctx context.Context) ([]Resource, error) {
	items, err := paginate[resourceWire](ctx, c, "resources/list", "resources")
	if err != nil {
		return nil, err
	}
	out := make([]Resource, len(items))
	for i, w := range items {
		uri := w.URI
		out[i] = Resource{URI: uri, Name: w.Name, Description: w.Description, MIMEType: w.MIMEType,
			Read: func(ctx context.Context) ([]byte, error) { return c.readFirst(ctx, uri) }}
	}
	return out, nil
}

// ResourceTemplates lists the server's resource templates; each Read
// expands the template and reads through the client.
func (c *Client) ResourceTemplates(ctx context.Context) ([]ResourceTemplate, error) {
	items, err := paginate[resourceWire](ctx, c, "resources/templates/list", "resourceTemplates")
	if err != nil {
		return nil, err
	}
	out := make([]ResourceTemplate, len(items))
	for i, w := range items {
		tmpl := w.URITemplate
		out[i] = ResourceTemplate{URITemplate: tmpl, Name: w.Name, Description: w.Description, MIMEType: w.MIMEType,
			Read: func(ctx context.Context, vars map[string]string) ([]byte, error) {
				return c.readFirst(ctx, expandTemplate(tmpl, vars))
			}}
	}
	return out, nil
}

func (c *Client) readFirst(ctx context.Context, uri string) ([]byte, error) {
	cs, err := c.ReadResource(ctx, uri)
	if err != nil {
		return nil, err
	}
	if len(cs) == 0 {
		return nil, ErrNotFound
	}
	return cs[0].Data, nil
}

// ReadResource reads a resource by URI.
func (c *Client) ReadResource(ctx context.Context, uri string) ([]ResourceContent, error) {
	raw, err := c.request(ctx, "resources/read", map[string]any{"uri": uri})
	if err != nil {
		return nil, err
	}
	var res struct {
		Contents []struct {
			URI      string  `json:"uri"`
			MIMEType string  `json:"mimeType"`
			Text     *string `json:"text"`
			Blob     string  `json:"blob"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("mcp: resources/read result: %w", err)
	}
	out := make([]ResourceContent, len(res.Contents))
	for i, rc := range res.Contents {
		out[i] = ResourceContent{URI: rc.URI, MIMEType: rc.MIMEType}
		if rc.Text != nil {
			out[i].Data = []byte(*rc.Text)
			continue
		}
		if out[i].Data, err = base64.StdEncoding.DecodeString(rc.Blob); err != nil {
			return nil, fmt.Errorf("mcp: resources/read blob: %w", err)
		}
	}
	return out, nil
}

// Prompts lists the server's prompts; each Get renders through the client.
func (c *Client) Prompts(ctx context.Context) ([]Prompt, error) {
	type wire struct {
		Name        string      `json:"name"`
		Description string      `json:"description"`
		Arguments   []PromptArg `json:"arguments"`
	}
	items, err := paginate[wire](ctx, c, "prompts/list", "prompts")
	if err != nil {
		return nil, err
	}
	out := make([]Prompt, len(items))
	for i, w := range items {
		name := w.Name
		out[i] = Prompt{Name: name, Description: w.Description, Args: w.Arguments,
			Get: func(ctx context.Context, args map[string]string) ([]PromptMessage, error) {
				return c.GetPrompt(ctx, name, args)
			}}
	}
	return out, nil
}

// GetPrompt renders a prompt. Non-text message content is left out.
func (c *Client) GetPrompt(ctx context.Context, name string, args map[string]string) ([]PromptMessage, error) {
	params := map[string]any{"name": name}
	if len(args) > 0 {
		params["arguments"] = args
	}
	raw, err := c.request(ctx, "prompts/get", params)
	if err != nil {
		return nil, err
	}
	var res struct {
		Messages []struct {
			Role    string  `json:"role"`
			Content Content `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("mcp: prompts/get result: %w", err)
	}
	var out []PromptMessage
	for _, m := range res.Messages {
		if m.Content.Type == "text" {
			out = append(out, PromptMessage{Role: m.Role, Text: m.Content.Text})
		}
	}
	return out, nil
}
