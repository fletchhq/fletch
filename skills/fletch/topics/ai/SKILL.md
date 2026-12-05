---
name: ai
description: "Use when calling an LLM, streaming or structured output, defining model tools, or testing AI code."
---

# AI

Read when a change generates text or objects with a model, defines tools, or tests AI code.

## Rules

- Core `ai` is stdlib-only; import a provider module (`ai/openai`, `ai/anthropic`, `ai/gemini`) and pass its model, such as `openai.New(key).Model(id)`, to `ai.GenerateText`, `ai.StreamText`, or `ai.GenerateObject[T]`.
- Take model IDs, keys, and prices from `config`; Fletch ships no model catalog or `ai.Pricing` table.
- Define tools with `ai.NewTool[In, Out]` and mark them `ai.ReadOnly()`, `ai.Destructive()`, or `ai.RequireApproval()`; a tool that needs approval needs an `ai.WithApprover`.
- Cap loops with `ai.WithMaxSteps` and `ai.Budget`; match `ai.ErrRateLimited` and the other sentinels with `errors.Is`, and `*ai.SchemaError` with `errors.As`.
- Use `ai.Failover(primary, fallbacks...)` for backups; it switches only on `ai.Failoverable(err)`, never after content has streamed.
- Prompts and answers stay out of traces unless `ai.WithContentCapture()` is set; pair it with `ai.Redact(obs.PHIRedactor(), ai.RedactPrompt)` for regulated data.
- Trace with `provider.AIObserver()` from `obs`, and watch runs in the dev dashboard with an `airec.Recorder` as the `ai` panel.
- Stream to browsers with `vercel.Encode(vercel.NewSink(w), events)` from `ai/stream/vercel`.

## Tools

- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")

## Docs

- `fletch docs show ai`

## Cloud Provider Drivers
- `ai/bedrock`: `cfg, _ := config.LoadDefaultConfig(ctx); m := bedrock.New(bedrockruntime.NewFromConfig(cfg)).Model(modelID)` (AWS SDK v2 Converse/ConverseStream, SigV4, `DefaultMaxTokens = 4096`, `Provider = "bedrock"`). Never hard-code model IDs.
- `ai/vertex`: `c, err := vertex.New(ctx, project, location); m := c.Model(modelID)` (reuses `ai/gemini` codecs with Google ADC OAuth `Scope = "https://www.googleapis.com/auth/cloud-platform"`, keeps provider `"gemini"` so `Request.Provider["gemini"]` and hosted tools apply; also `vertex.NewWithTokenSource`, `vertex.WithBaseURL`, `vertex.WithTransport`, `vertex.BaseURL`).

## Vectors and RAG
- `ai`: `VectorStore` (`Upsert`, `Query`, `Delete`), `VectorDoc{ID, Vector, Text, Meta}`, `VectorHit{VectorDoc, Score}`, `ai.SimilaritySearch(store, embedder, ns, k)` (read-only `ai.Tool`).
- `nock/schema`: `ColumnDef.Vector(dim int)` (Postgres `vector(dim)`, SQLite float32 `BLOB`) and `TableDef.IndexUsing(name, method, opclass string, cols ...string)` (Postgres emits `CREATE EXTENSION IF NOT EXISTS vector` + `USING` index; SQLite skips index).
- `ai/nock`: `ainock.Vectors(db, dim)` (`ai_vectors`, Postgres `pgvector` HNSW / SQLite exact cosine scan up to ~100k vectors/namespace), `ainock.VectorTable(dim)`, `ainock.VectorSQL(dialect, dim)` (returns `up, down, err`), `ainock.CreateVectorTable(ctx, db, dim)`, `ainock.Links(db)`.

## Evals and Agent Kit CLI
- Put evals in `*_eval_test.go` with `//go:build eval`: `eval.Run(t, eval.Model(m, opts...), eval.Cases{{Input: "...", Expect: eval.Rubric("...")}}, eval.Judge(judge), eval.Threshold(0.8), eval.Repeat(3))`. Also `eval.Func`, `eval.Evaluate`, `eval.Contains`, `eval.CheckFunc`, `eval.DefaultThreshold` (`0.8`), `eval.ReportDirEnv` (`"FLETCH_EVAL_REPORT_DIR"`).
- Run evals: `fletch test --evals [--baseline <file>] [--tolerance 0.05] [--json] [packages and go test flags...]` (writes `.fletch/evals/<ts>.json`, diffs newest baseline, fails on failures or regressions past tolerance).
- Scaffold: `fletch new <name> --template agent`, `fletch make agent|tool|eval|mcp-server <name> [--module assistant]`. Standalone reference (no meta-module): `examples/standalone-ai`.

## Done when

- [ ] Model IDs and keys come from config, and every tool loop has a step or budget cap.
- [ ] Tests use `aitest.NewModel` or a cassette, never a live API.
- [ ] Prompts with personal data are redacted before they reach the model or an observer.
