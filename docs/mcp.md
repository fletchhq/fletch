# MCP (`ai/mcp`)

`github.com/fletchhq/fletch/ai/mcp` builds Model Context Protocol servers and clients with only the Go standard library. It has no third-party dependencies and imports nothing from Fletch, `ai` included.

## Protocol versions

`mcp.LatestProtocol` is `"2026-07-28"`. That revision is stateless: each request carries its version in `_meta`, clients start with `server/discover`, and HTTP requests carry the `Mcp-Method` and `Mcp-Name` headers. Servers and clients drop back on their own to `"2025-11-25"`, `"2025-06-18"` and `"2025-03-26"`. Those revisions use the `initialize` / `notifications/initialized` handshake and, over HTTP, an `Mcp-Session-Id` header.

`mcp.SupportedProtocols()` returns the list, newest first. `mcp.WithProtocolVersion(v)` asks a client to try one revision first.

## Build a server

`mcp.NewServer(name, version string, opts ...mcp.ServerOption) *mcp.Server` takes these options:

- `mcp.WithTools(ts ...mcp.ToolHandler)`
- `mcp.WithResources(rs ...mcp.Resource)`
- `mcp.WithResourceTemplates(ts ...mcp.ResourceTemplate)`
- `mcp.WithPrompts(ps ...mcp.Prompt)`
- `mcp.WithVisible(fn func(ctx context.Context, name string) bool)`
- `mcp.WithAllowedOrigins(origins ...string)`
- `mcp.WithAuthenticator(fn func(ctx context.Context, token string) (context.Context, error))`
- `mcp.WithProtectedResource(md mcp.ResourceMetadata)`

`NewServer` panics on a duplicate tool or prompt name, a duplicate resource URI, or `WithProtectedResource` without `WithAuthenticator`. These are programming errors.

A tool implements `mcp.ToolHandler`. It can also implement these interfaces:

- `mcp.ToolOutputSchema` (`OutputSchema() json.RawMessage`) publishes a JSON Schema for the result.
- `mcp.ToolAnnotated` (`ReadOnly() bool`, `Destructive() bool`) sets the read-only and destructive hints.
- `mcp.ToolAuthorizer` (`Authorize(ctx context.Context) error`) checks the caller before each call. An error reaches the client as a tool error.

`WithVisible` hides tools, resources and prompts from a caller. A hidden tool cannot be called and a hidden resource or prompt cannot be read. `WithAllowedOrigins` limits which browser `Origin` headers an HTTP request may carry.

### Transports

One `*mcp.Server` serves both transports:

- `srv.Handler() http.Handler` is Streamable HTTP. POST carries one JSON-RPC message, and the server answers with JSON or an event stream.
- `srv.ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error` serves newline-delimited JSON-RPC, for local CLIs and editors.

Mount the HTTP handler on the router with `Mount`. `Router.Handle` takes a method as its first argument, and MCP uses POST, GET and DELETE on one path. `Mount` serves every method under the prefix and passes the path to the handler unchanged.

```go
srv := mcp.NewServer("billing", "1.0.0",
	mcp.WithTools(lookupInvoice),
	mcp.WithAllowedOrigins("https://app.example.com"),
	mcp.WithVisible(func(ctx context.Context, name string) bool {
		return canSeeTool(ctx, name)
	}),
)

r.Mount("/mcp", srv.Handler())
```

For stdio, call `srv.ServeStdio(ctx, os.Stdin, os.Stdout)` from a command's entry point.

## Share tools with `ai`

`mcp.ToolHandler` has the same method set as `ai.Tool`:

```go
type ToolHandler interface {
	Name() string
	Description() string
	InputSchema() json.RawMessage
	Call(ctx context.Context, args json.RawMessage) (json.RawMessage, error)
}
```

Go interfaces match structurally, so `ai/mcp` never imports `ai` and neither direction needs an adapter:

- A tool from `ai.NewTool[In, Out]` goes straight into `mcp.WithTools(...)`.
- `(*mcp.Client).Tools(ctx)` returns `[]*mcp.RemoteTool`, which go straight into `ai.WithTools(...)`.

## Authentication and OAuth metadata

`srv.Handler()` composes with Fletch's auth middleware (`auth/apikey`, `auth/oidc`, `auth/jwt`, `auth/rbac`). To have the MCP server check bearer tokens and put the caller on `ctx`, pass `mcp.WithAuthenticator`:

```go
srv := mcp.NewServer("billing", "1.0.0",
	mcp.WithTools(lookupInvoice),
	mcp.WithAuthenticator(func(ctx context.Context, token string) (context.Context, error) {
		return verifyToken(ctx, token)
	}),
	mcp.WithProtectedResource(mcp.ResourceMetadata{
		Resource:             "https://api.example.com/mcp",
		AuthorizationServers: []string{"https://auth.example.com"},
		ScopesSupported:      []string{"invoices:read"},
	}),
)
```

`mcp.WithProtectedResource` makes the server an OAuth 2.1 resource server under RFC 9728. It needs `WithAuthenticator`, which validates the tokens your authorization server issues. A request without a valid token gets a `WWW-Authenticate: Bearer` challenge that names the metadata document. The authenticator can return `*mcp.InsufficientScopeError{Scope: "..."}` for a valid token that lacks a scope, and the client is asked for that scope.

The metadata is served at any path ending in `/.well-known/oauth-protected-resource` under the handler. When the handler sits under a prefix such as `/mcp`, also mount `srv.ProtectedResourceHandler()` at the site root:

```go
r.Mount("/mcp", srv.Handler())
r.Mount("/.well-known/oauth-protected-resource", srv.ProtectedResourceHandler())
```

Fletch does not host an OAuth authorization server. Point `ResourceMetadata` at your own provider, and enforce fine-grained access with `auth/*` middleware, `mcp.WithVisible` and `mcp.ToolAuthorizer`.

## Build a client

Three constructors connect to a server:

- `mcp.Dial(ctx, url string, opts ...mcp.ClientOption) (*mcp.Client, error)` for Streamable HTTP.
- `mcp.Exec(ctx, cmd *exec.Cmd, opts ...mcp.ClientOption) (*mcp.Client, error)` for a stdio subprocess.
- `mcp.Connect(ctx, r io.Reader, w io.Writer, opts ...mcp.ClientOption) (*mcp.Client, error)` for a reader and writer you already have.

Client options:

- `mcp.WithBearer(fn func(ctx context.Context) (string, error))` supplies a bearer token for each HTTP request.
- `mcp.WithClientInfo(name, version string)` sets the client name and version.
- `mcp.WithHTTPClient(hc *http.Client)` replaces the HTTP client.
- `mcp.WithProtocolVersion(v string)` asks for one revision first.

| Method | Purpose |
| --- | --- |
| `Tools(ctx)` | List tools as `[]*mcp.RemoteTool`, usable with `ai.WithTools` |
| `CallTool(ctx, name, args json.RawMessage)` | Call a tool and get an `*mcp.CallResult` |
| `Resources(ctx)` | List resources |
| `ResourceTemplates(ctx)` | List resource templates |
| `ReadResource(ctx, uri)` | Read a resource by URI |
| `Prompts(ctx)` | List prompts |
| `GetPrompt(ctx, name, args map[string]string)` | Render a prompt |
| `Info()` | The server's name, version and negotiated protocol |
| `Close()` | Close the client and its transport |

```go
client, err := mcp.Dial(ctx, "https://mcp.example.com/mcp",
	mcp.WithBearer(func(ctx context.Context) (string, error) { return token(ctx) }),
	mcp.WithClientInfo("my-app", "1.0.0"),
)
if err != nil {
	return err
}
defer client.Close()

tools, err := client.Tools(ctx)
```

### Errors

Match failures with `errors.Is` and `errors.As`:

- `mcp.ErrNotFound`: a missing tool, resource or prompt.
- `*mcp.ToolError`: the tool ran and reported an error.
- `*mcp.RPCError`: a JSON-RPC protocol error.
- `*mcp.HTTPError`: a non-2xx HTTP response.
- `*mcp.InsufficientScopeError`: the token lacks a scope.

## Test with `mcptest`

`github.com/fletchhq/fletch/ai/mcp/mcptest` tests a `*mcp.Server` in process, with no network port:

- `mcptest.NewClient(t, srv, opts...)` returns an `*mcp.Client` wired to `srv` over an in-memory pipe, closed when the test ends.
- `mcptest.Call(srv, name, args)` calls a tool. The result has `AssertOK(t)`, `AssertToolError(t)`, `AssertRPCError(t, code)`, `AssertContains(t, want)` and `AssertJSON(t, want)`.
- `mcptest.ReadResource(srv, uri)` reads a resource. The result has `AssertOK(t)`, `AssertRPCError(t, code)` and `AssertContains(t, want)`.
- `mcptest.GetPrompt(srv, name, args)` renders a prompt, with the same three assertions.
- `mcptest.Transcript(t, srv, path)` replays a golden JSON-RPC transcript: each `-> ` line is sent and the `<- ` lines after it must match the server's answers as JSON. `MCPTEST_UPDATE=1` rewrites the file with the actual answers.

```go
func TestLookupInvoice(t *testing.T) {
	srv := newBillingMCPServer(t)

	mcptest.Call(srv, "lookup_invoice", map[string]any{"id": "INV-42"}).
		AssertOK(t).
		AssertContains(t, "INV-42")
}
```

The test-only `ai/mcp/conformance` module checks both directions of the wire format against the official `github.com/modelcontextprotocol/go-sdk` (v1.9.0), so `ai/mcp` itself has no dependencies.

## Inspect a server from the terminal

`fletch mcp inspect` connects with `mcp.Client` and prints what a server offers:

```text
fletch mcp inspect <url> [flags]
fletch mcp inspect [flags] -- <command> [args...]
```

With no action flag it lists tools, resources, resource templates and prompts. Flags:

| Flag | Meaning |
| --- | --- |
| `--call <tool>` | Call a tool; pass its arguments with `--args '{...}'` (a JSON object, default `{}`) |
| `--read <uri>` | Read a resource |
| `--prompt <name>` | Render a prompt; pass arguments with `--prompt-args '{...}'` (a JSON object of strings) |
| `--bearer-env <VAR>` | Send the token in `$VAR` as a Bearer token (HTTP only) |
| `--protocol <version>` | Ask for this MCP revision first |
| `--json` | Print JSON |

```bash
fletch mcp inspect https://mcp.example.com/mcp --bearer-env MCP_TOKEN
fletch mcp inspect https://mcp.example.com/mcp --call lookup_invoice --args '{"id":"INV-42"}'
fletch mcp inspect --json -- ./bin/my-mcp-server
```

The URL must start with `http://` or `https://`. For a stdio server, put the command after `--`.
