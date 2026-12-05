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

## Done when

- [ ] Model IDs and keys come from config, and every tool loop has a step or budget cap.
- [ ] Tests use `aitest.NewModel` or a cassette, never a live API.
- [ ] Prompts with personal data are redacted before they reach the model or an observer.
