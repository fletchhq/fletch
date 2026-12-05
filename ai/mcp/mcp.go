// Package mcp is a Model Context Protocol server and client on the standard
// library alone, with no other Fletch module, not even ai. It serves tools,
// resources, and prompts over stdio and Streamable HTTP, and its client
// turns a remote server's tools into values with the ai.Tool method set.
//
// It speaks protocol revision 2026-07-28 (stateless requests through
// server/discover and the _meta triple) and negotiates down to 2025-11-25,
// 2025-06-18, and 2025-03-26 (initialize and Mcp-Session-Id).
package mcp

import (
	"context"
	"encoding/json"
	"slices"
)

// LatestProtocol is the newest MCP revision this package speaks.
const LatestProtocol = "2026-07-28"

// latestLegacyProtocol is the newest revision that uses initialize.
const latestLegacyProtocol = "2025-11-25"

var supportedProtocols = []string{LatestProtocol, latestLegacyProtocol, "2025-06-18", "2025-03-26"}

// SupportedProtocols lists the revisions this package negotiates, newest
// first.
func SupportedProtocols() []string { return slices.Clone(supportedProtocols) }

// stateless reports whether v uses server/discover and per-request _meta
// instead of initialize and sessions.
func stateless(v string) bool { return v >= LatestProtocol }

// ToolHandler is a tool the server lists and calls. Its method set is the
// one of ai.Tool, so any ai.Tool is a ToolHandler and the reverse, with no
// import between the two modules.
type ToolHandler interface {
	Name() string
	Description() string
	// InputSchema is the JSON Schema of the arguments object.
	InputSchema() json.RawMessage
	Call(ctx context.Context, args json.RawMessage) (json.RawMessage, error)
}

// ToolOutputSchema is a ToolHandler that describes its result. The server
// lists the schema and returns an object result as structuredContent too.
type ToolOutputSchema interface {
	OutputSchema() json.RawMessage
}

// ToolAnnotated is a ToolHandler that says whether it changes anything.
// The server lists it as the readOnlyHint and destructiveHint annotations.
type ToolAnnotated interface {
	ReadOnly() bool
	Destructive() bool
}

// ToolAuthorizer is a ToolHandler that checks the caller before each call.
// An error is returned to the client as a tool error.
type ToolAuthorizer interface {
	Authorize(ctx context.Context) error
}

// Resource is a document the server lists and reads by URI.
type Resource struct {
	URI         string
	Name        string
	Description string
	MIMEType    string
	// Read returns the contents. A textual MIME type, or valid UTF-8 with
	// none, is sent as text; anything else as base64.
	Read func(ctx context.Context) ([]byte, error)
}

// ResourceTemplate is a family of resources named by an RFC 6570 URI
// template, such as "file:///{path}". {var} matches one path segment and
// {+var} the rest of the URI.
type ResourceTemplate struct {
	URITemplate string
	Name        string
	Description string
	MIMEType    string
	Read        func(ctx context.Context, vars map[string]string) ([]byte, error)
}

// Prompt is a message template the server lists and renders.
type Prompt struct {
	Name        string
	Description string
	Args        []PromptArg
	// Get renders the prompt. Required arguments are checked before it runs.
	Get func(ctx context.Context, args map[string]string) ([]PromptMessage, error)
}

// PromptArg is one argument of a Prompt.
type PromptArg struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// PromptMessage is one text message of a rendered prompt.
type PromptMessage struct {
	// Role is "user" or "assistant".
	Role string
	Text string
}

// ResourceContent is one item a resources/read returned.
type ResourceContent struct {
	URI      string
	MIMEType string
	Data     []byte
}

// Content is one item of a tool result.
type Content struct {
	// Type is "text", "image", "audio", "resource_link", or "resource".
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
	// Data is base64, for image and audio.
	Data string `json:"data,omitempty"`
	URI  string `json:"uri,omitempty"`
}

// CallResult is a tools/call result.
type CallResult struct {
	Content    []Content       `json:"content"`
	Structured json.RawMessage `json:"structuredContent,omitempty"`
	IsError    bool            `json:"isError,omitempty"`
}

// ResourceMetadata is the OAuth 2.0 Protected Resource Metadata (RFC 9728)
// a server publishes when an external authorization server issues its
// tokens. The server is a resource server only.
type ResourceMetadata struct {
	// Resource is the canonical URI of the MCP endpoint, such as
	// "https://api.example.com/mcp".
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers,omitempty"`
	ScopesSupported      []string `json:"scopes_supported,omitempty"`
	// BearerMethodsSupported defaults to ["header"].
	BearerMethodsSupported []string `json:"bearer_methods_supported,omitempty"`
	ResourceName           string   `json:"resource_name,omitempty"`
	ResourceDocumentation  string   `json:"resource_documentation,omitempty"`
}
