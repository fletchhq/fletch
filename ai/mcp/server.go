package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"slices"
	"strings"
	"unicode/utf8"
)

// Server answers MCP requests for a fixed set of tools, resources, and
// prompts. Serve it with Handler or ServeStdio; it is safe for concurrent
// use.
type Server struct {
	name, version string

	tools     []ToolHandler
	resources []Resource
	templates []ResourceTemplate
	prompts   []Prompt
	visible   func(ctx context.Context, name string) bool

	resourceMeta   *ResourceMetadata
	authenticate   func(ctx context.Context, token string) (context.Context, error)
	allowedOrigins []string

	sessions *sessionStore
}

// ServerOption configures NewServer.
type ServerOption func(*Server)

// WithTools adds tools. Any ai.Tool is a ToolHandler.
func WithTools(ts ...ToolHandler) ServerOption {
	return func(s *Server) { s.tools = append(s.tools, ts...) }
}

// WithResources adds resources.
func WithResources(rs ...Resource) ServerOption {
	return func(s *Server) { s.resources = append(s.resources, rs...) }
}

// WithResourceTemplates adds resource templates.
func WithResourceTemplates(ts ...ResourceTemplate) ServerOption {
	return func(s *Server) { s.templates = append(s.templates, ts...) }
}

// WithPrompts adds prompts.
func WithPrompts(ps ...Prompt) ServerOption {
	return func(s *Server) { s.prompts = append(s.prompts, ps...) }
}

// WithVisible hides tools, prompts, resources, and resource templates per
// request: fn gets the request context (with the authenticated principal
// over HTTP) and the item's name. A hidden tool cannot be called and a
// hidden resource or prompt cannot be read.
func WithVisible(fn func(ctx context.Context, name string) bool) ServerOption {
	return func(s *Server) { s.visible = fn }
}

// WithProtectedResource publishes md at /.well-known/oauth-protected-resource
// (RFC 9728) and names it in the WWW-Authenticate challenge of a request
// without a valid token. It needs WithAuthenticator, which validates the
// tokens the external authorization server issues.
func WithProtectedResource(md ResourceMetadata) ServerOption {
	return func(s *Server) { s.resourceMeta = &md }
}

// WithAuthenticator requires a bearer token on every Streamable HTTP
// request and validates it with fn, which returns the context the request
// is served with (carrying the principal, say). A request without a token
// or with one fn rejects gets 401 with a Bearer challenge; an
// *InsufficientScopeError gets 403. Stdio is not authenticated.
func WithAuthenticator(fn func(ctx context.Context, token string) (context.Context, error)) ServerOption {
	return func(s *Server) { s.authenticate = fn }
}

// WithAllowedOrigins lets browsers on these origins (such as
// "http://localhost:6274") call the HTTP handler. Requests from any other
// origin than the server's own are refused, against DNS rebinding.
func WithAllowedOrigins(origins ...string) ServerOption {
	return func(s *Server) { s.allowedOrigins = append(s.allowedOrigins, origins...) }
}

// InsufficientScopeError is returned by an authenticator for a valid token
// that lacks a scope; the client is asked for Scope.
type InsufficientScopeError struct {
	Scope string
}

func (e *InsufficientScopeError) Error() string {
	return "mcp: token lacks scope " + e.Scope
}

// NewServer returns a server named name. It panics on a duplicate tool or
// prompt name or resource URI, or on WithProtectedResource without
// WithAuthenticator: those are programming errors.
func NewServer(name, version string, opts ...ServerOption) *Server {
	s := &Server{name: name, version: version, sessions: newSessionStore()}
	for _, o := range opts {
		o(s)
	}
	seen := map[string]bool{}
	for _, t := range s.tools {
		mustUnique(seen, "tool", t.Name())
	}
	seen = map[string]bool{}
	for _, p := range s.prompts {
		mustUnique(seen, "prompt", p.Name)
	}
	seen = map[string]bool{}
	for _, r := range s.resources {
		mustUnique(seen, "resource", r.URI)
	}
	if s.resourceMeta != nil && s.authenticate == nil {
		panic("mcp: WithProtectedResource needs WithAuthenticator")
	}
	return s
}

func mustUnique(seen map[string]bool, kind, name string) {
	if seen[name] {
		panic(fmt.Sprintf("mcp: duplicate %s %q", kind, name))
	}
	seen[name] = true
}

func (s *Server) shown(ctx context.Context, name string) bool {
	return s.visible == nil || s.visible(ctx, name)
}

func (s *Server) capabilities() map[string]any {
	caps := map[string]any{}
	if len(s.tools) > 0 {
		caps["tools"] = map[string]any{}
	}
	if len(s.resources)+len(s.templates) > 0 {
		caps["resources"] = map[string]any{}
	}
	if len(s.prompts) > 0 {
		caps["prompts"] = map[string]any{}
	}
	if len(caps) == 0 {
		caps["tools"] = map[string]any{}
	}
	return caps
}

// Handle answers one JSON-RPC message, or a batch, and returns the
// response to write, or nil for notifications. It is the transport-neutral
// core of Handler and ServeStdio, for custom transports and tests.
func (s *Server) Handle(ctx context.Context, msg []byte) []byte {
	resp := s.handleRaw(ctx, msg)
	if resp == nil {
		return nil
	}
	b, err := marshalNoEscape(resp)
	if err != nil {
		b, _ = marshalNoEscape(errorResponse(nullID, CodeInternalError, err.Error()))
	}
	return b
}

// handleRaw returns a *response, a []*response for a batch, or nil.
func (s *Server) handleRaw(ctx context.Context, line []byte) any {
	line = bytes.TrimSpace(line)
	if !json.Valid(line) {
		return errorResponse(nullID, CodeParseError, "parse error")
	}
	if line[0] == '[' {
		var raws []json.RawMessage
		if json.Unmarshal(line, &raws) != nil || len(raws) == 0 {
			return errorResponse(nullID, CodeInvalidRequest, "invalid request")
		}
		var out []*response
		for _, raw := range raws {
			if r, _ := s.handleRaw(ctx, raw).(*response); r != nil {
				out = append(out, r)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	m, resp := decodeRequest(line)
	if resp != nil {
		return resp
	}
	if r := s.dispatch(ctx, m); r != nil {
		return r
	}
	return nil
}

// decodeRequest parses a request or notification, or returns the error
// response for a malformed one.
func decodeRequest(line []byte) (*message, *response) {
	var m message
	if len(line) == 0 || line[0] != '{' || json.Unmarshal(line, &m) != nil {
		return nil, errorResponse(nullID, CodeInvalidRequest, "invalid request")
	}
	if !validID(m.ID) {
		return nil, errorResponse(nullID, CodeInvalidRequest, "invalid request: id must be a string, a number, or null")
	}
	if m.JSONRPC != "2.0" || (m.Method == "" && m.Result == nil && m.Error == nil) {
		id := m.ID
		if len(id) == 0 {
			id = nullID
		}
		return nil, errorResponse(id, CodeInvalidRequest, "invalid request")
	}
	return &m, nil
}

// dispatch answers a request; notifications and responses get nil.
func (s *Server) dispatch(ctx context.Context, m *message) *response {
	if !m.isRequest() {
		return nil
	}
	version := requestMeta(m.Params)
	if version != "" && !slices.Contains(supportedProtocols, version) {
		data, _ := json.Marshal(map[string]any{"supported": supportedProtocols, "requested": version})
		return &response{JSONRPC: "2.0", ID: m.ID, Error: &RPCError{Code: CodeUnsupportedProtocol, Message: "unsupported protocol version " + version, Data: data}}
	}
	modern := version != "" && stateless(version)
	result, rerr := s.call(ctx, m, modern)
	if rerr != nil {
		return &response{JSONRPC: "2.0", ID: m.ID, Error: rerr}
	}
	if modern {
		result["resultType"] = "complete"
	}
	return &response{JSONRPC: "2.0", ID: m.ID, Result: result}
}

func invalidParams(msg string) *RPCError { return &RPCError{Code: CodeInvalidParams, Message: msg} }

func (s *Server) call(ctx context.Context, m *message, modern bool) (map[string]any, *RPCError) {
	if !s.offers(m.Method) {
		return nil, &RPCError{Code: CodeMethodNotFound, Message: "method not found: " + m.Method}
	}
	switch m.Method {
	case "initialize":
		if modern {
			return nil, &RPCError{Code: CodeMethodNotFound, Message: "initialize is not part of protocol " + LatestProtocol + "; use server/discover"}
		}
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &p)
		return map[string]any{
			"protocolVersion": negotiateLegacy(p.ProtocolVersion),
			"capabilities":    s.capabilities(),
			"serverInfo":      map[string]string{"name": s.name, "version": s.version},
		}, nil
	case "server/discover":
		if !modern {
			return nil, &RPCError{Code: CodeMethodNotFound, Message: "server/discover needs protocol " + LatestProtocol + " in _meta"}
		}
		return map[string]any{
			"supportedVersions": supportedProtocols,
			"capabilities":      s.capabilities(),
			"ttlMs":             0,
			"_meta":             map[string]any{metaServerInfo: map[string]string{"name": s.name, "version": s.version}},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": s.listTools(ctx)}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil || p.Name == "" {
			return nil, invalidParams("tools/call needs a tool name")
		}
		t := s.tool(ctx, p.Name)
		if t == nil {
			return nil, invalidParams("unknown tool " + p.Name)
		}
		if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
			p.Arguments = json.RawMessage("{}")
		}
		return callTool(ctx, t, p.Arguments), nil
	case "resources/list":
		return map[string]any{"resources": s.listResources(ctx)}, nil
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": s.listTemplates(ctx)}, nil
	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil || p.URI == "" {
			return nil, invalidParams("resources/read needs a uri")
		}
		return s.readResource(ctx, p.URI)
	case "prompts/list":
		return map[string]any{"prompts": s.listPrompts(ctx)}, nil
	case "prompts/get":
		var p struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil || p.Name == "" {
			return nil, invalidParams("prompts/get needs a prompt name")
		}
		return s.getPrompt(ctx, p.Name, p.Arguments)
	}
	return nil, &RPCError{Code: CodeMethodNotFound, Message: "method not found: " + m.Method}
}

// offers reports whether the server declares the capability method
// belongs to; it answers no resources or prompts method without one.
func (s *Server) offers(method string) bool {
	switch {
	case strings.HasPrefix(method, "resources/"):
		return len(s.resources)+len(s.templates) > 0
	case strings.HasPrefix(method, "prompts/"):
		return len(s.prompts) > 0
	}
	return true
}

// negotiateLegacy answers an initialize: the client's revision when this
// package speaks it with initialize, else the newest one that does.
func negotiateLegacy(v string) string {
	if slices.Contains(supportedProtocols, v) && !stateless(v) {
		return v
	}
	return latestLegacyProtocol
}

type toolEntry struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  *annotations    `json:"annotations,omitempty"`
}

type annotations struct {
	ReadOnlyHint    bool  `json:"readOnlyHint"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
}

func (s *Server) listTools(ctx context.Context) []toolEntry {
	out := []toolEntry{}
	for _, t := range s.tools {
		if !s.shown(ctx, t.Name()) {
			continue
		}
		e := toolEntry{Name: t.Name(), Description: t.Description(), InputSchema: t.InputSchema()}
		if len(bytes.TrimSpace(e.InputSchema)) == 0 {
			e.InputSchema = json.RawMessage(`{"type":"object"}`)
		}
		if schema, ok := outputSchema(t); ok {
			e.OutputSchema = schema
		}
		if a, ok := t.(ToolAnnotated); ok {
			e.Annotations = &annotations{ReadOnlyHint: a.ReadOnly()}
			if !a.ReadOnly() {
				d := a.Destructive()
				e.Annotations.DestructiveHint = &d
			}
		}
		out = append(out, e)
	}
	return out
}

// outputSchema is t's output schema when it describes an object, the only
// kind MCP allows; other tools are listed without one.
func outputSchema(t ToolHandler) (json.RawMessage, bool) {
	o, ok := t.(ToolOutputSchema)
	if !ok {
		return nil, false
	}
	schema := o.OutputSchema()
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(schema, &head) != nil || head.Type != "object" {
		return nil, false
	}
	return schema, true
}

func (s *Server) tool(ctx context.Context, name string) ToolHandler {
	for _, t := range s.tools {
		if t.Name() == name && s.shown(ctx, name) {
			return t
		}
	}
	return nil
}

// callTool runs t. Its errors, refusals, and panics are tool errors the
// model can read, not protocol errors.
func callTool(ctx context.Context, t ToolHandler, args json.RawMessage) (res map[string]any) {
	defer func() {
		if p := recover(); p != nil {
			res = toolErrorResult(fmt.Sprintf("tool %s panicked: %v", t.Name(), p))
		}
	}()
	if a, ok := t.(ToolAuthorizer); ok {
		if err := a.Authorize(ctx); err != nil {
			return toolErrorResult(err.Error())
		}
	}
	out, err := t.Call(ctx, args)
	if err != nil {
		return toolErrorResult(err.Error())
	}
	res = map[string]any{"content": []Content{{Type: "text", Text: string(out)}}}
	if _, ok := outputSchema(t); ok && len(bytes.TrimSpace(out)) > 0 && bytes.TrimSpace(out)[0] == '{' {
		res["structuredContent"] = json.RawMessage(out)
	}
	return res
}

func toolErrorResult(text string) map[string]any {
	return map[string]any{"content": []Content{{Type: "text", Text: text}}, "isError": true}
}

type resourceEntry struct {
	URI         string `json:"uri,omitempty"`
	URITemplate string `json:"uriTemplate,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

func (s *Server) listResources(ctx context.Context) []resourceEntry {
	out := []resourceEntry{}
	for _, r := range s.resources {
		if s.shown(ctx, r.Name) {
			out = append(out, resourceEntry{URI: r.URI, Name: r.Name, Description: r.Description, MIMEType: r.MIMEType})
		}
	}
	return out
}

func (s *Server) listTemplates(ctx context.Context) []resourceEntry {
	out := []resourceEntry{}
	for _, t := range s.templates {
		if s.shown(ctx, t.Name) {
			out = append(out, resourceEntry{URITemplate: t.URITemplate, Name: t.Name, Description: t.Description, MIMEType: t.MIMEType})
		}
	}
	return out
}

func (s *Server) readResource(ctx context.Context, uri string) (map[string]any, *RPCError) {
	var (
		data []byte
		mt   string
		err  error
		hit  bool
	)
	for _, r := range s.resources {
		if r.URI == uri && s.shown(ctx, r.Name) {
			hit, mt = true, r.MIMEType
			data, err = r.Read(ctx)
			break
		}
	}
	if !hit {
		for _, t := range s.templates {
			vars, ok := matchTemplate(t.URITemplate, uri)
			if ok && s.shown(ctx, t.Name) {
				hit, mt = true, t.MIMEType
				data, err = t.Read(ctx, vars)
				break
			}
		}
	}
	switch {
	case !hit:
		return nil, invalidParams("resource not found: " + uri)
	case errors.Is(err, ErrNotFound):
		return nil, invalidParams("resource not found: " + uri)
	case err != nil:
		return nil, &RPCError{Code: CodeInternalError, Message: err.Error()}
	}
	item := map[string]any{"uri": uri}
	if mt != "" {
		item["mimeType"] = mt
	}
	if textual(mt, data) {
		item["text"] = string(data)
	} else {
		item["blob"] = base64.StdEncoding.EncodeToString(data)
	}
	return map[string]any{"contents": []any{item}}, nil
}

// ErrNotFound is returned by a Resource or ResourceTemplate Read for a URI
// that names nothing; the client gets a resource-not-found error.
var ErrNotFound = errors.New("mcp: not found")

func textual(mt string, data []byte) bool {
	if mt == "" {
		return utf8.Valid(data)
	}
	base, _, err := mime.ParseMediaType(mt)
	if err != nil {
		base = mt
	}
	return strings.HasPrefix(base, "text/") || base == "application/json" || strings.HasSuffix(base, "+json") ||
		base == "application/xml" || strings.HasSuffix(base, "+xml") || base == "application/javascript" || base == "application/yaml"
}

type promptEntry struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	Arguments   []PromptArg `json:"arguments,omitempty"`
}

func (s *Server) listPrompts(ctx context.Context) []promptEntry {
	out := []promptEntry{}
	for _, p := range s.prompts {
		if s.shown(ctx, p.Name) {
			out = append(out, promptEntry{Name: p.Name, Description: p.Description, Arguments: p.Args})
		}
	}
	return out
}

func (s *Server) getPrompt(ctx context.Context, name string, args map[string]string) (map[string]any, *RPCError) {
	i := slices.IndexFunc(s.prompts, func(p Prompt) bool { return p.Name == name })
	if i < 0 || !s.shown(ctx, name) {
		return nil, invalidParams("unknown prompt " + name)
	}
	p := s.prompts[i]
	for _, a := range p.Args {
		if a.Required && args[a.Name] == "" {
			return nil, invalidParams(fmt.Sprintf("prompt %s needs argument %s", name, a.Name))
		}
	}
	if args == nil {
		args = map[string]string{}
	}
	msgs, err := p.Get(ctx, args)
	if err != nil {
		return nil, &RPCError{Code: CodeInternalError, Message: err.Error()}
	}
	type text struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type wire struct {
		Role    string `json:"role"`
		Content text   `json:"content"`
	}
	out := make([]wire, len(msgs))
	for i, m := range msgs {
		out[i] = wire{Role: m.Role, Content: text{Type: "text", Text: m.Text}}
	}
	res := map[string]any{"messages": out}
	if p.Description != "" {
		res["description"] = p.Description
	}
	return res, nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
