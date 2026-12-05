# Fletch AI SDK

The Fletch AI SDK provides text generation, streaming, structured output, tool calling, middleware, observability, and testing for Go applications. Everything builds with `CGO_ENABLED=0` and zero Node.

## Module Layout

Core `github.com/fletchhq/fletch/ai` is a stdlib-only leaf module with no upward Fletch dependencies. You can import it inside a Fletch app or in any standalone Go project.

Provider drivers and adapters live in separate modules so your binary only pulls in what you call:

| Module | Purpose |
| --- | --- |
| `github.com/fletchhq/fletch/ai` | Core interfaces, generation, streaming, tools, errors, failover, middleware |
| `github.com/fletchhq/fletch/ai/schema` | Reflection-cached JSON Schema generation from Go struct tags |
| `github.com/fletchhq/fletch/ai/openai` | OpenAI Responses API, OpenAI-compatible endpoints, Azure OpenAI, embeddings, images, speech, transcription |
| `github.com/fletchhq/fletch/ai/anthropic` | Anthropic Messages API, prompt caching, extended thinking, hosted tools |
| `github.com/fletchhq/fletch/ai/gemini` | Gemini Generative Language API, `responseSchema`, Google Search grounding, embeddings |
| `github.com/fletchhq/fletch/ai/stream/vercel` | Vercel AI SDK stream encoder |
| `github.com/fletchhq/fletch/ai/airec` | In-memory observer ring buffer for the Dev Dashboard AI panel |
| `github.com/fletchhq/fletch/ai/aitest` | Deterministic fake models, assertions, HTTP cassettes, contract tests |

All three provider modules talk directly to vendor APIs over Go's `net/http` with zero third-party SDK dependencies.

Fletch does not ship a catalog of model IDs or pricing tables. Pass model names from your own `config` or environment variables so upgrading a model never requires a framework release.

## Generation and Streaming

Use `ai.GenerateText` for buffered responses and `ai.StreamText` for incremental events. Prompt helpers (`ai.System`, `ai.User`, `ai.Assistant`, `ai.ToolMessage`) construct messages without boilerplate.

```go
client := openai.New(cfg.AI.OpenAIKey)
model := client.Model(cfg.AI.Model) // *openai.Model, an ai.Model; the name comes from config or env

res, err := ai.GenerateText(ctx, model,
    ai.Messages{
        ai.System("Answer in plain English. Keep replies under 3 sentences."),
        ai.User("What does CGO_ENABLED=0 guarantee?"),
    },
    ai.WithMaxTokens(256),
    ai.WithTemperature(0.2),
)
if err != nil {
    return err
}
fmt.Println(res.Text()) // res is an *ai.Response; res.Usage counts tokens
```

A prompt is a single `ai.Message` or an `ai.Messages` conversation.

`ai.StreamText` returns an `iter.Seq2[ai.Event, error]`. Range over it to handle each event (`ai.TextDelta`, `ai.ToolCallStart`, `ai.Finish`, and so on), or drain it into the final `*ai.Response` with `ai.Collect`. Breaking out of the loop cancels the run.

```go
events := ai.StreamText(ctx, model,
    ai.User(prompt),
    ai.WithSystem("You are a concise SQL reviewer."),
)
res, err := ai.Collect(events)
```

### Generation Options

| Option | Behavior |
| --- | --- |
| `ai.WithSystem` | Sets the system instruction |
| `ai.WithMaxTokens` | Caps output tokens |
| `ai.WithTemperature` | Sets sampling temperature |
| `ai.WithReasoning` | Configures reasoning / extended thinking with `ai.ReasoningOptions{Effort, BudgetTokens}` |
| `ai.WithCache` | Marks prompt-cache breakpoints (`ai.CacheSystem`, `ai.CacheTools`, `ai.CacheHistory`, combined with `\|`) where supported |
| `ai.WithTools` | Attaches local or provider-hosted tools |
| `ai.WithToolChoice` | Controls automatic, required, or specific tool selection |
| `ai.WithMaxSteps` | Caps tool-loop iterations |
| `ai.WithMiddleware` | Attaches per-step middleware (`Budget`, `Guard`, `Redact`, `RouteModel`) |
| `ai.WithObserver` | Attaches an `ai.Observer` (such as `obs.Provider.AIObserver` or an `airec.Recorder`) |
| `ai.WithRepair` | Sets how many times invalid structured output goes back to the model with its validation errors (default 1) |
| `ai.WithContentCapture` | Opts into capturing prompts and responses in observability spans (off by default) |
| `ai.WithProviderOptions` | Passes provider-specific fields through, keyed by provider name, without leaking vendor types into core |
| `ai.WithApprover` | Decides tool calls that need approval |
| `ai.WithMeta` | Attaches string labels to the run's steps and observer reports |

## Structured Output

`ai.GenerateObject[T]` and `ai.StreamObject[T]` decode model output directly into a typed Go value.

`ai/schema` derives and caches JSON Schema via reflection from standard struct tags:

- `json:"field,omitempty"` controls property names and required fields.
- `validate:"min=,max=,oneof="` emits numeric/length bounds and enum constraints.
- `desc:"..."` populates field descriptions sent to the model.

The `validate` rules map to JSON Schema the same way `fletch gen openapi` does. `schema.For[T]()` returns the cached `*schema.Schema` directly.

```go
type TicketTriage struct {
    Priority string   `json:"priority" validate:"oneof=low medium high" desc:"Urgency level"`
    Summary  string   `json:"summary" validate:"min=10,max=200" desc:"One-line summary"`
    Tags     []string `json:"tags" desc:"Up to three topic labels"`
}

triage, res, err := ai.GenerateObject[TicketTriage](ctx, model,
    ai.User(ticketBody),
    ai.WithRepair(2),
)
if err != nil {
    var schemaErr *ai.SchemaError
    if errors.As(err, &schemaErr) {
        // Inspect validation or decode failure details.
    }
    return err
}
```

Malformed JSON or schema violations trigger up to `WithRepair(n)` repair turns before `ai.GenerateObject` returns `*ai.SchemaError`. `ai.StreamObject[T]` yields `iter.Seq2[ai.Partial[T], error]`, where each `ai.Partial[T]` holds the latest `Value` and a `Done` flag.

## Tools

`ai.Tool` is a stdlib-only interface. Define typed tools with `ai.NewTool[In, Out]`, which derives the input schema from `In`. `ai.Tools(...)` checks that names are unique and returns an `*ai.Toolset`; pass its `Tools()` slice to `ai.WithTools`.

```go
type LookupOrderIn struct {
    OrderID string `json:"order_id" desc:"Customer order identifier"`
}

type LookupOrderOut struct {
    Status string `json:"status"`
    Total  int64  `json:"total_cents"`
}

lookupOrder := ai.NewTool[LookupOrderIn, LookupOrderOut](
    "lookup_order",
    "Fetch current status and total for an order ID.",
    func(ctx context.Context, in LookupOrderIn) (LookupOrderOut, error) {
        return orders.Lookup(ctx, in.OrderID)
    },
    ai.ReadOnly(),
    ai.ToolTimeout(5*time.Second),
)

tools, err := ai.Tools(lookupOrder)
if err != nil {
    return err
}

res, err := ai.GenerateText(ctx, model, ai.User("Where is order ord_123?"),
    ai.WithTools(tools.Tools()...),
    ai.WithMaxSteps(4),
)
```

### Tool Options

- `ReadOnly` marks a tool as side-effect-free.
- `Destructive` flags mutating or irreversible actions.
- `RequireApproval` makes calls wait for approval, either every call or only those where a predicate over the decoded input returns true. Set an `ai.Approver` with `ai.WithApprover`, or the run ends with `ai.FinishApproval` and lists the waiting calls in `Response.Approvals`.
- `ToolTimeout` bounds per-call execution time.
- `Deferred` keeps a tool's full schema out of the initial prompt until loaded on demand.

When a `Toolset` contains `Deferred` tools, providers that support native deferred tool loading use it directly. On providers without native deferred loading, Fletch emulates discovery via a BM25-backed `search_tools` meta-tool (once a toolset holds `ai.DefaultToolSearchThreshold` deferred tools; change it with `ai.WithToolSearchThreshold`) so large tool catalogs do not bloat every request.

If a model emits malformed JSON arguments for a tool call, call-time JSON repair attempts to recover valid arguments before invoking the handler.

### Provider-Hosted Tools

Hosted tools implement `ai.HostedTool`. Pass them alongside local tools in `ai.WithTools`:

- **OpenAI:** `openai.WebSearch()`, `openai.FileSearch(storeIDs...)`
- **Anthropic:** `anthropic.WebSearch(maxUses ...int)`, `anthropic.WebFetch()`, `anthropic.CodeExecution()`
- **Gemini:** `gemini.GoogleSearch()`

Hosted tools are bound to their vendor. See [Typed Errors and Failover](#typed-errors-and-failover) for how `ai.Failover` handles them.

## Providers

### OpenAI (`ai/openai`)

- `openai.New(key)` targets the OpenAI Responses API.
- `openai.Compatible(baseURL, key)` talks to OpenAI-compatible servers including Ollama, vLLM, Groq, xAI, DeepSeek, Mistral, OpenRouter, and Together.
- `openai.Azure(endpoint, deployment, key)` returns the `*openai.Model` of an Azure OpenAI deployment.

`New` and `Compatible` return an `*openai.Client`; call `client.Model(id)` for text. Both take `openai.Option`s such as `WithBaseURL`, `WithHTTPClient`, `WithHeader`, and `WithName`. `openai.WithChatCompletions()` makes `New` speak Chat Completions instead.

Besides text and structured generation, the client builds `EmbeddingModel(id)` (`ai.Embedder`), `ImageModel(id)` (`ai.ImageGenerator`), `SpeechModel(id)` (`ai.SpeechGenerator`), and `TranscriptionModel(id)` (`ai.Transcriber`).

### Anthropic (`ai/anthropic`)

- `anthropic.New(key)` returns an `*anthropic.Client`; `client.Model(id)` returns the model.
- Supports prompt-cache breakpoints (`ai.WithCache`), extended thinking (`ai.WithReasoning`), and hosted tools (`anthropic.WebSearch()`, `anthropic.WebFetch()`, `anthropic.CodeExecution()`). `anthropic.WithBeta(flag)` adds an `anthropic-beta` flag.
- The Messages API requires `max_tokens`; without `ai.WithMaxTokens` the driver sends `anthropic.DefaultMaxTokens` (4096).

### Gemini (`ai/gemini`)

- `gemini.New(key)` returns a `*gemini.Client`; `client.Model(id)` returns the model and `client.EmbeddingModel(id)` an `ai.Embedder`.
- Maps `ai/schema` output onto `responseSchema` and supports Google Search grounding (`gemini.GoogleSearch()`).

## Typed Errors and Failover

Provider failures normalize to sentinel errors and `*ai.ProviderError` (which exposes `RetryAfter` when the upstream returns a retry hint):

- `ai.ErrRateLimited`
- `ai.ErrOverloaded`
- `ai.ErrInsufficientCredits`
- `ai.ErrInvalidRequest`
- `ai.ErrContextLength`
- `ai.ErrContentFiltered`
- `ai.ErrStopped`

Check `ai.Failoverable(err)` to test whether an error is eligible for fallback. Wrap a primary model and fallbacks with `ai.Failover`:

```go
model := ai.Failover(primary, backupA, backupB) // an ai.Model
```

`ai.Failover` enforces three rules:

1. It fails over only when `ai.Failoverable(err)` is true. Bad requests or context-length errors surface immediately.
2. On streams, failover happens strictly before the first content event is emitted. Once tokens have started flowing to the caller, the stream fails instead of splicing two completions together.
3. Requests that include provider-hosted tools only fail over to models from the same provider.

## Per-Step Middleware

Attach middleware with `ai.WithMiddleware(...)`. Middleware runs around each step of a generation or tool loop.

- **`ai.Budget(limits ...ai.Limit)`**: stops a run before a step that would pass any limit. The limits are `ai.MaxSteps(n)`, `ai.MaxInputTokens(n)`, `ai.MaxTotalTokens(n)`, and `ai.MaxCost(usd, pricing)`. Cost caps use your own `ai.Pricing`, a map from model ID to `ai.Price` in USD per million tokens; Fletch ships no built-in prices.
- **`ai.Guard(gs ...ai.Guardrail)`**: runs guardrails on each step's input and output (and on tool calls, for guardrails that implement `ai.ToolCallGuardrail`). A refusal returns `*ai.GuardrailError`.
- **`ai.Redact(r ai.Redactor, scope ai.RedactScope)`**: rewrites text with `r`. `ai.RedactPrompt` also hides values from the model; `ai.RedactObserver` hides them only from observers.
- **`ai.RouteModel(fn func(s *ai.Step) ai.Model)`**: picks each step's model, for example a smaller model for simple steps. Returning nil keeps the step's model.

Middleware (or any code) ends a run early with `ai.Stop(reason)`, which matches `ai.ErrStopped`.

```go
pricing := ai.Pricing{
    cfg.AI.Model: {Input: 2.50, Output: 10.00}, // your numbers, USD per million tokens
}

res, err := ai.GenerateText(ctx, model, msgs,
    ai.WithTools(lookupOrder),
    ai.WithMaxSteps(6),
    ai.WithMiddleware(
        ai.Redact(obs.PHIRedactor(), ai.RedactPrompt),
        ai.Budget(ai.MaxTotalTokens(16000), ai.MaxCost(0.10, pricing)),
        ai.Guard(myGuardrail), // myGuardrail implements ai.Guardrail
    ),
)
```

## Observability and Dev Dashboard

Create an observer from your `obs.Provider` with `provider.AIObserver(opts ...obs.AIOption)` and pass it with `ai.WithObserver`:

- Emits OTel GenAI semantic convention spans and Prometheus counters.
- Keeps prompt and completion content **off** by default. Pass `ai.WithContentCapture()` to opt in; content capture runs after `ai.Redact` middleware so redacted values stay redacted.
- Redacts captured content with `obs.PHIRedactor()` by default. Swap it with `obs.WithAIContentRedactor(r)`.
- Pair `obs.PHIRedactor()` with `ai.Redact` when handling regulated data.

```go
provider := obs.New()
res, err := ai.GenerateText(ctx, model, prompt, ai.WithObserver(provider.AIObserver()))
```

To inspect live calls in the Fletch Dev Dashboard, record runs with `airec.New(n, opts ...airec.Option)` from `github.com/fletchhq/fletch/ai/airec`, which keeps the last `n` runs. A `*airec.Recorder` is an `ai.Observer`: pass it with `ai.WithObserver(rec)`. Register its `Panel` and `Action` methods as the panel with ID `ai`, and the dashboard draws runs, steps, tokens, tool input and output, and approvals. `airec.WithPricing(p)` adds a cost column.

`rec.Approver()` returns an `ai.Approver` for development that waits until you press Approve or Reject in the panel.

```go
rec := airec.New(100)
// per call: ai.WithObserver(rec), and ai.WithApprover(rec.Approver()) in dev

app := fletch.New(
    fletch.WithDevDashboard(fletch.DevDashboard{
        Panels: []fletch.DevPanel{
            {ID: "ai", Title: "AI", Data: rec.Panel, Action: rec.Action},
        },
    }),
)
```

## Frontend Streaming (Vercel AI SDK)

`github.com/fletchhq/fletch/ai/stream/vercel` encodes Fletch stream events in the Vercel AI SDK wire format for browser clients. `vercel.NewSink(w)` sets the required response headers (`vercel.Headers`) and `vercel.Encode` writes events until the stream ends, then `[DONE]`. A stream error is sent to the client as an error chunk and also returned. `vercel.WithMessageID(id)` sets the assistant message ID.

```go
func streamHandler(w http.ResponseWriter, r *http.Request) {
    events := ai.StreamText(r.Context(), model, ai.User(prompt))
    if err := vercel.Encode(vercel.NewSink(w), events); err != nil {
        // The client already got an error chunk; log it.
        slog.Error("ai stream", "err", err)
    }
}
```

### AG-UI (`ai/stream/agui`)

For CopilotKit and other AG-UI clients, `github.com/fletchhq/fletch/ai/stream/agui` (part of the stdlib-only `ai` module) encodes an `iter.Seq2[ai.Event, error]` stream as AG-UI SSE events. Use `agui.Headers` for response headers and `agui.NewSink(w)` to adapt an `http.ResponseWriter` to `agui.Sink`:

```go
err := agui.Encode(
	agui.NewSink(w),
	events,
	agui.WithRunID(runID),
	agui.WithThreadID(threadID),
)
```

## Testing

`github.com/fletchhq/fletch/ai/aitest` gives you deterministic unit tests without hitting live APIs:

- **Scripted fake models:** `aitest.NewModel(replies ...aitest.Reply)` returns an `*aitest.Model` that gives one turn per call. Build replies with `aitest.Text`, `aitest.CallTool(name, args)`, `aitest.Object`, and `aitest.Error`. `aitest.Func` answers from a function and `aitest.Fail(err)` fails every call. `m.As(provider, id)` renames a fake for failover and routing tests.
- **Assertions:** `aitest.AssertToolCalled(t, m, name, ...aitest.CallMatcher)` with `aitest.ArgsEqual`, and `aitest.AssertPrompted(t, m, ...aitest.PromptMatcher)` with `aitest.Contains`. `m.Requests()` and `m.ToolCalls()` expose what the fake saw.
- **HTTP cassettes:** `aitest.NewCassette(t, path)` replays a recorded exchange; `cassette.Client()` gives the `*http.Client` to hand to a provider's `WithHTTPClient`. Run with `AI_RECORD=1` to call the real API and save fixtures, then replay offline in CI.
- **Provider conformance:** run `aitest.ModelContract` against any custom `ai.Model` to verify error mapping, streaming, and tool-loop invariants.

```go
func TestOrderSupport(t *testing.T) {
    m := aitest.NewModel(
        aitest.CallTool("lookup_order", `{"order_id":"ord_123"}`),
        aitest.Text("Order ord_123 shipped yesterday."),
    )

    answer, err := runSupport(t.Context(), m, "Where is order ord_123?")
    if err != nil {
        t.Fatal(err)
    }
    if answer != "Order ord_123 shipped yesterday." {
        t.Fatalf("answer = %q", answer)
    }

    aitest.AssertToolCalled(t, m, "lookup_order", aitest.ArgsEqual(`{"order_id":"ord_123"}`))
    aitest.AssertPrompted(t, m, aitest.Contains("ord_123"))
}
```

## Cloud Provider Drivers

### AWS Bedrock (`ai/bedrock`)

`github.com/fletchhq/fletch/ai/bedrock` calls the AWS SDK v2 Bedrock Runtime `Converse` and `ConverseStream` APIs with standard SigV4 signing:

```go
cfg, err := config.LoadDefaultConfig(ctx)
if err != nil {
	return err
}
m := bedrock.New(bedrockruntime.NewFromConfig(cfg)).Model(modelID)
```

Read `modelID` from app configuration rather than hard-coding model identifiers. `bedrock.Provider` is `"bedrock"` and `bedrock.DefaultMaxTokens` is `4096`.

### Google Vertex AI (`ai/vertex`)

`github.com/fletchhq/fletch/ai/vertex` reuses the `ai/gemini` wire codecs over Google Application Default Credentials OAuth (`vertex.Scope = "https://www.googleapis.com/auth/cloud-platform"`):

```go
c, err := vertex.New(ctx, project, location)
if err != nil {
	return err
}
m := c.Model(modelID)
```

For custom credentials or endpoints, use `vertex.NewWithTokenSource(project, location, ts, opts...)` with `vertex.WithBaseURL` or `vertex.WithTransport` (`vertex.BaseURL(project, location)` builds the default regional endpoint).

`ai/vertex` keeps the provider name `"gemini"`, so `Request.Provider["gemini"]` options and Gemini hosted tools apply without changes.

## Vectors and RAG

Core `ai` defines the minimal vector retrieval types:

- `ai.VectorStore` with `Upsert`, `Query`, and `Delete`.
- `ai.VectorDoc{ID, Vector, Text, Meta}` and `ai.VectorHit{VectorDoc, Score}`.
- `ai.SimilaritySearch(store, embedder, ns, k)`: returns a read-only `ai.Tool` that embeds the query and searches namespace `ns` for the top `k` hits.

### Nock Vector Store (`ai/nock`)

`github.com/fletchhq/fletch/ai/nock` provides `ainock.Vectors(db, dim)`, an `ai.VectorStore` implementation backed by the `ai_vectors` table:

- **Postgres**: stores `vector(dim)` columns with a `pgvector` HNSW index.
- **SQLite**: stores little-endian float32 blobs and runs a pure-Go exact cosine scan (practical up to roughly 100k vectors per namespace).

Schema and DDL helpers:

- `ainock.VectorTable(dim)`: returns the `nock/schema` table definition for `ai_vectors`.
- `ainock.VectorSQL(dialect, dim)`: returns `(up, down string, err error)`, the DDL that creates and drops the table for a `nock.Dialect`.
- `ainock.CreateVectorTable(ctx, db, dim)`: runs the `up` DDL against a `nock.Executor`.

## Evals (`ai/eval`)

Put behavioral evaluations in `*_eval_test.go` files gated behind `//go:build eval` so regular `go test ./...` runs stay fast and free of live model calls.

```go
//go:build eval

package evals_test

import (
	"testing"

	"github.com/fletchhq/fletch/ai/eval"
)

func TestAssistantHelpfulness(t *testing.T) {
	eval.Run(t,
		eval.Model(m, opts...),
		eval.Cases{
			{Input: "How do I reset my password?", Expect: eval.Rubric("Explains the reset flow clearly without inventing URLs.")},
		},
		eval.Judge(judge),
		eval.Threshold(0.8),
		eval.Repeat(3),
	)
}
```

Key primitives:

- `eval.Model(m, opts...)` and `eval.Func`: wrap a model or custom Go function as the eval target.
- `eval.Evaluate(ctx, target, cases, opts...)`: programmatic runner when you are outside `testing.T`.
- `eval.Rubric(...)`, `eval.Contains(subs...)`, and `eval.CheckFunc`: expectation checkers.
- `eval.Judge(judge)`, `eval.Threshold(score)` (default `eval.DefaultThreshold = 0.8`), and `eval.Repeat(n)`: configure LLM-as-judge grading, pass thresholds, and multi-run averaging.
- `eval.ReportDirEnv` (`"FLETCH_EVAL_REPORT_DIR"`): environment variable controlling where JSON eval reports are written.

Run eval suites and compare against prior baselines with `fletch test --evals` (see [CLI and AX](cli-and-ax.md)).
