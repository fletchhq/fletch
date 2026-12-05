// Package gemini is the Gemini API (Generative Language API) driver for
// package ai, written on net/http. It supports streaming, responseSchema
// structured output, thinking, Google Search grounding, and embeddings.
//
//	c := gemini.New(os.Getenv("GEMINI_API_KEY"))
//	res, err := ai.GenerateText(ctx, c.Model("gemini-3-flash"), ai.User("Hi"))
package gemini

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/internal/wire"
	"github.com/fletchhq/fletch/ai/schema"
)

// DefaultBaseURL is the Gemini API.
const DefaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// Client is a Gemini API client. It is safe for concurrent use.
type Client struct {
	key     string
	baseURL string
	http    *http.Client
	header  http.Header
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the HTTP client. Default http.DefaultClient.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.http = hc } }

// WithBaseURL sets the API base URL, such as a proxy.
func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = strings.TrimSuffix(u, "/") } }

// WithHeader adds a header to every request.
func WithHeader(k, v string) Option { return func(c *Client) { c.header.Add(k, v) } }

// New returns a client. The key is sent in the x-goog-api-key header.
func New(key string, opts ...Option) *Client {
	c := &Client{key: key, baseURL: DefaultBaseURL, http: http.DefaultClient, header: http.Header{}}
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *Client) post(ctx context.Context, model, method string, query url.Values, body any) (*http.Response, error) {
	h := c.header.Clone()
	if c.key != "" {
		h.Set("x-goog-api-key", c.key)
	}
	u := c.baseURL + "/models/" + url.PathEscape(model) + ":" + method
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return wire.Post(ctx, c.http, u, h, body, func(status int, hh http.Header, b []byte) error {
		err := wire.StatusError("gemini", model, status, hh, b)
		var pe *ai.ProviderError
		if errors.As(err, &pe) && pe.RetryAfter == 0 {
			pe.RetryAfter = retryDelay(b)
		}
		return err
	})
}

// retryDelay reads the google.rpc.RetryInfo detail Gemini sends instead of
// a Retry-After header.
func retryDelay(body []byte) time.Duration {
	var e struct {
		Error struct {
			Details []struct {
				Type       string `json:"@type"`
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return 0
	}
	for _, d := range e.Error.Details {
		if strings.HasSuffix(d.Type, "RetryInfo") {
			if v, err := time.ParseDuration(d.RetryDelay); err == nil {
				return v
			}
		}
	}
	return 0
}

// Model returns the model id, such as "gemini-3-flash".
func (c *Client) Model(id string) *Model { return &Model{c: c, id: id} }

// Model is one Gemini model. It implements ai.Model.
type Model struct {
	c  *Client
	id string
}

// Provider returns "gemini".
func (m *Model) Provider() string { return "gemini" }

// ID returns the model ID.
func (m *Model) ID() string { return m.id }

type hosted struct {
	name string
	spec map[string]any
}

func (h *hosted) Name() string                 { return h.name }
func (h *hosted) Description() string          { return "Gemini hosted " + h.name }
func (h *hosted) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (h *hosted) HostedBy() string             { return "gemini" }
func (h *hosted) Call(context.Context, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("gemini: hosted tools run at Google")
}

// GoogleSearch grounds answers in Google Search results.
func GoogleSearch() ai.HostedTool {
	return &hosted{name: "google_search", spec: map[string]any{"googleSearch": map[string]any{}}}
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// syntheticID marks call IDs made up for calls Gemini sent without one;
// they are not sent back.
const syntheticID = "gemini-call-"

func (m *Model) body(req *ai.Request) (map[string]any, error) {
	body := map[string]any{}
	system := req.System
	type content struct {
		Role  string `json:"role"`
		Parts []any  `json:"parts"`
	}
	var contents []*content
	add := func(role string, parts ...any) {
		if len(parts) == 0 {
			return
		}
		if n := len(contents); n > 0 && contents[n-1].Role == role {
			contents[n-1].Parts = append(contents[n-1].Parts, parts...)
			return
		}
		contents = append(contents, &content{Role: role, Parts: parts})
	}
	for _, msg := range req.Messages {
		switch msg.Role {
		case ai.RoleSystem:
			system = strings.TrimSpace(system + "\n\n" + msg.Text())
		case ai.RoleUser:
			var parts []any
			for _, p := range msg.Parts {
				switch x := p.(type) {
				case ai.Text:
					parts = append(parts, map[string]any{"text": x.Text})
				case ai.Image:
					parts = append(parts, media(cmp.Or(x.MIMEType, "image/png"), x.URL, x.Data))
				case ai.File:
					parts = append(parts, media(cmp.Or(x.MIMEType, "application/pdf"), cmp.Or(x.URL, x.FileID), x.Data))
				case ai.Audio:
					parts = append(parts, media(cmp.Or(x.MIMEType, "audio/wav"), "", x.Data))
				}
			}
			add("user", parts...)
		case ai.RoleAssistant:
			var parts []any
			for _, p := range msg.Parts {
				switch x := p.(type) {
				case ai.Text:
					if x.Text != "" {
						parts = append(parts, map[string]any{"text": x.Text})
					}
				case ai.ToolCall:
					if x.Hosted {
						continue
					}
					fc := map[string]any{"name": x.Name, "args": argsObject(x.Args)}
					if !strings.HasPrefix(x.ID, syntheticID) && x.ID != "" {
						fc["id"] = x.ID
					}
					part := map[string]any{"functionCall": fc}
					if x.Signature != "" {
						part["thoughtSignature"] = x.Signature
					}
					parts = append(parts, part)
				}
			}
			add("model", parts...)
		case ai.RoleTool:
			var parts []any
			for _, p := range msg.Parts {
				r, ok := p.(ai.ToolResult)
				if !ok {
					continue
				}
				fr := map[string]any{"name": r.Name, "response": responseObject(r.Output, r.IsError)}
				if !strings.HasPrefix(r.CallID, syntheticID) && r.CallID != "" {
					fr["id"] = r.CallID
				}
				parts = append(parts, map[string]any{"functionResponse": fr})
			}
			add("user", parts...)
		}
	}
	body["contents"] = contents
	if system != "" {
		body["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": system}}}
	}
	var decls []any
	var tools []any
	for _, t := range req.Tools {
		if h, ok := t.(ai.HostedTool); ok {
			hh, mine := h.(*hosted)
			if !mine {
				return nil, wire.HostedError("gemini", h)
			}
			tools = append(tools, hh.spec)
			continue
		}
		d := map[string]any{"name": t.Name(), "description": t.Description()}
		in := t.InputSchema()
		if len(in) == 0 {
			in = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		if s, err := schema.Transform(in, "gemini"); err == nil {
			d["parameters"] = json.RawMessage(s)
		} else {
			d["parametersJsonSchema"] = in
		}
		decls = append(decls, d)
	}
	if len(decls) > 0 {
		tools = append([]any{map[string]any{"functionDeclarations": decls}}, tools...)
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	switch req.ToolChoice {
	case ai.ToolAuto:
	case ai.ToolNone:
		body["toolConfig"] = map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
	case ai.ToolRequired:
		body["toolConfig"] = map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}
	default:
		body["toolConfig"] = map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY", "allowedFunctionNames": []string{string(req.ToolChoice)}}}
	}
	gc := map[string]any{}
	if req.MaxTokens > 0 {
		gc["maxOutputTokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		gc["temperature"] = *req.Temperature
	}
	if r := req.Reasoning; r != nil {
		tc := map[string]any{"includeThoughts": true}
		if r.BudgetTokens > 0 {
			tc["thinkingBudget"] = r.BudgetTokens
		} else if r.Effort != "" {
			tc["thinkingLevel"] = r.Effort
		}
		gc["thinkingConfig"] = tc
	}
	if req.Output != nil {
		gc["responseMimeType"] = "application/json"
		if s, err := schema.Transform(req.Output.JSON, "gemini"); err == nil {
			gc["responseSchema"] = json.RawMessage(s)
		} else {
			gc["responseJsonSchema"] = req.Output.JSON
		}
	}
	if len(gc) > 0 {
		body["generationConfig"] = gc
	}
	wire.Merge(body, req.Provider["gemini"])
	return body, nil
}

func media(mime, uri string, data []byte) map[string]any {
	if uri != "" {
		return map[string]any{"fileData": map[string]any{"mimeType": mime, "fileUri": uri}}
	}
	return map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": b64(data)}}
}

func argsObject(a json.RawMessage) json.RawMessage {
	if len(a) == 0 || !json.Valid(a) {
		return json.RawMessage("{}")
	}
	return a
}

// responseObject wraps a tool output in the object functionResponse
// requires.
func responseObject(out json.RawMessage, isErr bool) any {
	if isErr {
		return map[string]any{"error": json.RawMessage(argsOrNull(out))}
	}
	if len(out) > 0 && out[0] == '{' && json.Valid(out) {
		return out
	}
	return map[string]any{"result": json.RawMessage(argsOrNull(out))}
}

func argsOrNull(b json.RawMessage) json.RawMessage {
	if len(b) == 0 || !json.Valid(b) {
		return json.RawMessage("null")
	}
	return b
}

type part struct {
	Text             string `json:"text"`
	Thought          bool   `json:"thought"`
	ThoughtSignature string `json:"thoughtSignature"`
	FunctionCall     *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
	ExecutableCode      json.RawMessage `json:"executableCode"`
	CodeExecutionResult json.RawMessage `json:"codeExecutionResult"`
}

type response struct {
	Candidates []struct {
		Content struct {
			Parts []part `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
}

func (r *response) usage() ai.Usage {
	u := r.UsageMetadata
	if u == nil {
		return ai.Usage{}
	}
	return ai.Usage{Input: u.PromptTokenCount, Output: u.CandidatesTokenCount + u.ThoughtsTokenCount, CacheRead: u.CachedContentTokenCount, Reasoning: u.ThoughtsTokenCount}
}

func finishReason(r string, m ai.Message) ai.FinishReason {
	switch r {
	case "STOP", "":
		if len(m.ToolCalls()) > 0 {
			return ai.FinishToolCalls
		}
		return ai.FinishStop
	case "MAX_TOKENS":
		return ai.FinishLength
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY":
		return ai.FinishContentFilter
	}
	return ai.FinishOther
}

func (m *Model) blocked(r *response) error {
	if r.PromptFeedback != nil && r.PromptFeedback.BlockReason != "" && len(r.Candidates) == 0 {
		return &ai.ProviderError{Provider: "gemini", Model: m.id, Code: r.PromptFeedback.BlockReason, Message: "prompt blocked", Err: ai.ErrContentFiltered}
	}
	return nil
}

// parts converts a chunk's parts. calls numbers the function calls so far,
// for the synthetic IDs of calls that come without one.
func parts(ps []part, calls *int) []ai.Part {
	var out []ai.Part
	for _, p := range ps {
		switch {
		case p.FunctionCall != nil:
			*calls++
			id := p.FunctionCall.ID
			if id == "" {
				id = fmt.Sprintf("%s%d", syntheticID, *calls)
			}
			out = append(out, ai.ToolCall{ID: id, Name: p.FunctionCall.Name, Args: argsObject(p.FunctionCall.Args), Signature: p.ThoughtSignature})
		case p.Thought:
			out = append(out, ai.Reasoning{Text: p.Text, Signature: p.ThoughtSignature})
		case p.Text != "":
			out = append(out, ai.Text{Text: p.Text})
		}
	}
	return out
}

// Generate sends one request.
func (m *Model) Generate(ctx context.Context, req *ai.Request) (*ai.Response, error) {
	body, err := m.body(req)
	if err != nil {
		return nil, err
	}
	res, err := m.c.post(ctx, m.id, "generateContent", nil, body)
	if err != nil {
		return nil, err
	}
	var r response
	raw, err := wire.DecodeJSON(res, &r)
	if err != nil {
		return nil, err
	}
	if err := m.blocked(&r); err != nil {
		return nil, err
	}
	msg := ai.Message{Role: ai.RoleAssistant}
	finish := ""
	calls := 0
	if len(r.Candidates) > 0 {
		msg.Parts = parts(r.Candidates[0].Content.Parts, &calls)
		finish = r.Candidates[0].FinishReason
	}
	return &ai.Response{Message: msg, FinishReason: finishReason(finish, msg), Usage: r.usage(), Raw: raw}, nil
}

// Stream sends one streaming request.
func (m *Model) Stream(ctx context.Context, req *ai.Request) iter.Seq2[ai.Event, error] {
	return func(yield func(ai.Event, error) bool) {
		body, err := m.body(req)
		if err != nil {
			yield(nil, err)
			return
		}
		res, err := m.c.post(ctx, m.id, "streamGenerateContent", url.Values{"alt": {"sse"}}, body)
		if err != nil {
			yield(nil, err)
			return
		}
		defer res.Body.Close()
		var (
			text, think strings.Builder
			thinkSig    string
			calls       []ai.ToolCall
			n           int
			finish      string
			usage       ai.Usage
		)
		for ev, err := range wire.Events(res.Body) {
			if err != nil {
				yield(nil, err)
				return
			}
			var r response
			if ev.Data == "" || json.Unmarshal([]byte(ev.Data), &r) != nil {
				continue
			}
			if r.Error != nil && (r.Error.Message != "" || r.Error.Status != "") {
				code := r.Error.Status
				switch {
				case code != "":
				case r.Error.Code == 429:
					code = "RESOURCE_EXHAUSTED"
				case r.Error.Code >= 500:
					code = "UNAVAILABLE"
				}
				yield(nil, wire.StreamError("gemini", m.id, code, r.Error.Message))
				return
			}
			if err := m.blocked(&r); err != nil {
				yield(nil, err)
				return
			}
			if r.UsageMetadata != nil {
				usage = r.usage()
			}
			if len(r.Candidates) == 0 {
				continue
			}
			c := r.Candidates[0]
			if c.FinishReason != "" {
				finish = c.FinishReason
			}
			for _, p := range parts(c.Content.Parts, &n) {
				var evs []ai.Event
				switch x := p.(type) {
				case ai.Text:
					text.WriteString(x.Text)
					evs = []ai.Event{ai.TextDelta(x)}
				case ai.Reasoning:
					think.WriteString(x.Text)
					thinkSig = cmp.Or(x.Signature, thinkSig)
					evs = []ai.Event{ai.ReasoningDelta{Text: x.Text}}
				case ai.ToolCall:
					calls = append(calls, x)
					evs = []ai.Event{ai.ToolCallStart{ID: x.ID, Name: x.Name}, ai.ToolCallDelta{ID: x.ID, Args: string(x.Args)}, ai.ToolCallEnd{Call: x}}
				}
				for _, e := range evs {
					if !yield(e, nil) {
						return
					}
				}
			}
		}
		msg := ai.Message{Role: ai.RoleAssistant}
		if think.Len() > 0 {
			msg.Parts = append(msg.Parts, ai.Reasoning{Text: think.String(), Signature: thinkSig})
		}
		if text.Len() > 0 {
			msg.Parts = append(msg.Parts, ai.Text{Text: text.String()})
		}
		for _, c := range calls {
			msg.Parts = append(msg.Parts, c)
		}
		if finish == "" && len(msg.Parts) == 0 {
			yield(nil, fmt.Errorf("gemini: stream ended with no candidate: %w", wire.ErrNoBody))
			return
		}
		yield(ai.Finish{Response: &ai.Response{Message: msg, FinishReason: finishReason(finish, msg), Usage: usage}}, nil)
	}
}

// EmbeddingModel returns an ai.Embedder for model id, such as
// "gemini-embedding-001".
func (c *Client) EmbeddingModel(id string) *EmbeddingModel { return &EmbeddingModel{c: c, id: id} }

// EmbeddingModel is a Gemini embedding model.
type EmbeddingModel struct {
	c  *Client
	id string
}

// Embed returns one vector per input string. ai.WithEmbedTask sets the
// taskType, such as "RETRIEVAL_QUERY".
func (e *EmbeddingModel) Embed(ctx context.Context, in []string, opts ...ai.EmbedOption) (ai.Embeddings, error) {
	cfg := ai.NewEmbedConfig(opts...)
	reqs := make([]any, len(in))
	for i, s := range in {
		r := map[string]any{"model": "models/" + e.id, "content": map[string]any{"parts": []any{map[string]any{"text": s}}}}
		if cfg.Task != "" {
			r["taskType"] = cfg.Task
		}
		if cfg.Dimensions > 0 {
			r["outputDimensionality"] = cfg.Dimensions
		}
		reqs[i] = r
	}
	res, err := e.c.post(ctx, e.id, "batchEmbedContents", nil, map[string]any{"requests": reqs})
	if err != nil {
		return ai.Embeddings{}, err
	}
	var out struct {
		Embeddings []struct {
			Values []float32 `json:"values"`
		} `json:"embeddings"`
	}
	if _, err := wire.DecodeJSON(res, &out); err != nil {
		return ai.Embeddings{}, err
	}
	if len(out.Embeddings) != len(in) {
		return ai.Embeddings{}, fmt.Errorf("gemini: %d embeddings for %d inputs", len(out.Embeddings), len(in))
	}
	vecs := make([][]float32, len(in))
	for i, v := range out.Embeddings {
		vecs[i] = v.Values
	}
	return ai.Embeddings{Vectors: vecs}, nil
}
