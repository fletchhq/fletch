# Stability

From v1.0, the Crest plugin API and the nine subsystem contracts are stable under semantic versioning: no v1.x release removes or changes them, so a plugin or an adapter written against v1.0 keeps building and working until v2.

## What is frozen

| Package | Contracts |
| --- | --- |
| `crest/plugin` | `ElementPlugin`, `ElementSpec`, `AttrSpec`, `AttrType`, `Mode`, `BuildContext`, `Result`, `RuntimeCall`, `AssetSink`, `AssetRef`, `BuildCache`, `Key`, `Diagnostic`, `Fix`, `Severity` |
| `crest/ast` | The nodes `ElementPlugin.Build` receives and returns: `Node`, `Element`, `Attribute`, `TextNode`, `ExprNode`, `IfNode`, `ForNode`, `Pos`, `Error` |
| `assets` | `Resolver`, `Asset`, `Manifest`, `Description` |
| `assets/pipeline` | `Pipeline`, `Transformer`, `Input`, `Output`, `File`, `DevEvent` |
| `images` | `Service`, `Source`, `Processor`, `VariantStore`, `Authorizer`, `Prewarmer`, `Opener`, `Ref`, `Op`, `Preset`, `Picture`, `VariantKey` |
| `storage` | `Store`, `ObjectInfo`, `Description` |
| `cache` | `Cache`, `Description` |
| `quiver` | `Queue`, `Driver`, `Periodic`, `Spec`, `Observer`, `JobArgs`, `Job`, `RawJob`, `Handle`, `Enqueue`, `Schedule`, `Every` (v2 since v1.5) |
| `auth` | `Authenticator`, `SessionStore`, `Session`, `Description` |
| `pubsub` | `Broker`, `RawMessage`, `Message`, `Handler`, `Topic`, `TypedTopic`, `Publish`, `Subscribe`, `Bus` (v2 since v1.6) |
| `mail` | `Mailer`, `Message`, `Description` |
| `data` | `Describer`, `Observer`, the context helpers (`WithDB`, `DB`), read-only transactions, and migrations; the database handle itself is the standard `*sql.DB` |
| `ai` | The core AI contracts: `Model`, `Tool`, `TypedTool`, `Message`, `Part`, `Event`, `Request`, `Response`, `Middleware`, `Observer`, `Guardrail`, `Limit`, `Approver`, `Embedder`, `Reranker`, `ImageGenerator`, `SpeechGenerator`, `Transcriber`, plus `GenerateText`, `StreamText`, `GenerateObject`, `StreamObject`, `NewTool`, `Failover`, and `Budget` |
| `ai/mcp` | `Server`, `Client`, `ServerOption`, `ClientOption`, `ToolHandler`, `ToolAnnotated`, `ToolAuthorizer`, `ToolOutputSchema`, `Resource`, `ResourceTemplate`, `Prompt`, `CallResult`, `Content`, `RemoteTool`, `ResourceMetadata`, `RPCError`, `HTTPError`, `InsufficientScopeError` |

The table names the contracts adapters and plugins implement. The guarantee covers the whole exported API of these packages: every exported type, field, struct tag, method, function, constant value, and variable. Constructors such as `storage.Disk` and `cache.Memory` are included.

`TestAPIFreeze` in the root module enforces this. It type-checks every package above, records its exported API in `testdata/api_freeze.txt` with resolved variable types, constant values, and flattened interface method sets, and fails CI when a recorded line is removed or changed, or when an existing interface gains a method or an embedded type:

```sh
GOWORK=off CGO_ENABLED=0 go test -run TestAPIFreeze .
```

A new function, type, field, or optional interface is an additive change: record it with `go test -run TestAPIFreeze . -update` and commit the snapshot in the same change. In review, a snapshot diff that removes or edits a line is a v2 change.

## Extending a frozen interface

A frozen interface never gets a new method, because every adapter outside this repository would stop compiling. New capability goes into a separate optional interface, and callers check for it with a type assertion:

```go
// Prewarmer makes variants ahead of the first request.
type Prewarmer interface {
	Prewarm(ctx context.Context, ref Ref, presets ...string) error
}

if pw, ok := svc.(images.Prewarmer); ok {
	err = pw.Prewarm(ctx, ref)
}
```

The v1.0 API already works this way:

- `images.Prewarmer` is implemented by the local image service; hosted providers make variants on demand and skip it.
- `quiver.Periodic` is implemented by queues that run schedules; `quiver.Every` returns `ErrNoPeriodic` for the others.
- `data.Describer` is implemented by the handles from `data/sqlite` and `data/postgres`.

A helper that falls back when the assertion fails, like `quiver.Every`, keeps call sites short.

New fields can be added to frozen structs. Write struct literals of Fletch types with field names (`storage.ObjectInfo{Key: k}`), since unkeyed literals stop compiling when a field is added.

## What is not frozen

These can change in a minor release; the release notes say when they do:

- The Crest compiler and language server (`crest/tools`), and `fletch.plugins.go` build internals other than the `crest/plugin` API.
- `fletch` and `crest` CLI flags and output. The `fletch check --json` shape (`ax.Diagnostic`) may gain fields; plugins report through the frozen `plugin.Diagnostic`.
- The agent surface: the `fletch inspect` and MCP tool set (tools may be added), the generated `AGENTS.md` and skills, and the docs index format.
- The Live wire protocol, the browser runtime, and the `/_fletch/*` endpoints. Client and server ship together in one module version.
- Tier 3 islands: `live/wasm` and `fletch island`. See benchmarks for the measured size budget and what was not measured.
- `admin` and its packages (`admin/ui`, `admin/admintest`), and `fletch.MountAdmin`. The admin API will be proposed for a freeze once real panels have been built on it.
- `ai/agent`, `ai/nock`, `ai/live`, `ai/agent/web`, `ai/stream/agui`, `ai/stream/vercel`, `ai/airec`, `ai/aitest`, `ai/schema`, `ai/mcp/mcptest`, and the AI provider modules (`ai/openai`, `ai/anthropic`, `ai/gemini`). They are experimental during the AI Umbrella rollout. Only the core `ai` and `ai/mcp` packages are frozen, as listed above.
- The root `fletch` meta-module, `router`, `live`, `obs`, `testkit`, and the provider modules (`storage/s3`, `cache/redis`, `quiver/postgres`, `quiver/sqs`, and the rest). Each follows semver on its own module tag, but they are not part of this freeze or its snapshot.

Behavior notes that are part of a provider, not of the contract, stay in that provider's docs, such as the differences between the SQLite and Postgres job backends.
