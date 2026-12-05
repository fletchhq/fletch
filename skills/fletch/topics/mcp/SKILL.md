---
name: mcp
description: "Use when building an MCP server or client with ai/mcp, exposing ai.Tool handlers over Streamable HTTP or stdio, configuring RFC 9728 OAuth metadata, or testing with mcptest."
---

# MCP

Read when a change builds or connects to an MCP server with `ai/mcp`.

## Rules

- `github.com/fletchhq/fletch/ai/mcp` is a stdlib-only leaf module that imports nothing from Fletch, `ai` included. Keep it that way.
- Pass `ai.NewTool[In, Out]` tools straight to `mcp.WithTools`, and `(*mcp.Client).Tools(ctx)` straight to `ai.WithTools`. Do not write adapters.
- Leave protocol negotiation alone (`mcp.LatestProtocol` is `"2026-07-28"`, with fallback to `"2025-11-25"`, `"2025-06-18"` and `"2025-03-26"`). Pin with `mcp.WithProtocolVersion` only for a peer that cannot negotiate.
- Mount the HTTP handler with `r.Mount("/mcp", srv.Handler())`, not `r.Handle`, which needs a method. Put it behind `auth/apikey`, `auth/oidc`, `auth/jwt` or `auth/rbac`, or check tokens with `mcp.WithAuthenticator`. Set `mcp.WithAllowedOrigins` on endpoints a browser can reach.
- `mcp.WithProtectedResource` needs `mcp.WithAuthenticator` and serves RFC 9728 metadata for an external OAuth 2.1 provider. Under a prefix, also mount `srv.ProtectedResourceHandler()` at `/.well-known/oauth-protected-resource`. Fletch hosts no authorization server.
- Limit what each caller sees with `mcp.WithVisible` and `mcp.ToolAuthorizer`. Return `*mcp.InsufficientScopeError` from the authenticator for a missing scope.
- `fletch mcp` stays in `cmd/fletch`; an app binary links `ai/mcp` only when the app hosts or calls MCP itself.
- Test in process with `ai/mcp/mcptest`: `mcptest.NewClient`, `mcptest.Call(...).AssertOK(t)`, `mcptest.ReadResource`, `mcptest.GetPrompt`, `mcptest.Transcript`.

## Tools

- `fletch mcp` serves the project tools, the bundled docs as `fletch-docs://<id>` resources, and the topic skills as prompts.
- `fletch mcp inspect <url>` or `fletch mcp inspect -- <cmd> [args...]` lists a server's tools, resources and prompts; `--call`, `--read` and `--prompt` act on one.
- `fletch ax sync --agents=claude,cursor,codex,gemini,vscode,opencode` (alias `fletch ax init`) writes each editor's MCP config and skills.

## Docs

- `fletch docs show mcp`
- `fletch docs show cli-and-ax`

## Done when

- [ ] The server or client uses `ai/mcp` directly, with no third-party MCP SDK and no `ai.Tool` wrappers.
- [ ] HTTP endpoints check authentication and origins, and limit visibility or scopes per caller.
- [ ] `mcptest` covers tool calls, tool errors, and every resource and prompt.
