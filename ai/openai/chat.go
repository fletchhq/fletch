package openai

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"strings"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/internal/wire"
	"github.com/fletchhq/fletch/ai/schema"
)

func (m *Model) chatBody(req *ai.Request, stream bool) (map[string]any, error) {
	body := map[string]any{"model": m.id}
	var msgs []any
	if req.System != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": req.System})
	}
	for _, msg := range req.Messages {
		switch msg.Role {
		case ai.RoleSystem:
			msgs = append(msgs, map[string]any{"role": "system", "content": msg.Text()})
		case ai.RoleUser:
			var content []any
			for _, p := range msg.Parts {
				switch x := p.(type) {
				case ai.Text:
					content = append(content, map[string]any{"type": "text", "text": x.Text})
				case ai.Image:
					url := x.URL
					if url == "" {
						url = dataURL(cmp.Or(x.MIMEType, "image/png"), x.Data)
					}
					content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
				case ai.Audio:
					format := strings.TrimPrefix(cmp.Or(x.MIMEType, "audio/wav"), "audio/")
					if format == "mpeg" {
						format = "mp3"
					}
					content = append(content, map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": b64(x.Data), "format": format}})
				case ai.File:
					f := map[string]any{}
					if x.FileID != "" {
						f["file_id"] = x.FileID
					} else {
						f["filename"] = cmp.Or(x.Name, "file")
						f["file_data"] = dataURL(cmp.Or(x.MIMEType, "application/pdf"), x.Data)
					}
					content = append(content, map[string]any{"type": "file", "file": f})
				}
			}
			if len(content) == 1 {
				if t, ok := msg.Parts[0].(ai.Text); ok {
					msgs = append(msgs, map[string]any{"role": "user", "content": t.Text})
					continue
				}
			}
			msgs = append(msgs, map[string]any{"role": "user", "content": content})
		case ai.RoleAssistant:
			out := map[string]any{"role": "assistant"}
			var calls []any
			for _, c := range msg.ToolCalls() {
				if c.Hosted {
					continue
				}
				calls = append(calls, map[string]any{"id": c.ID, "type": "function", "function": map[string]any{"name": c.Name, "arguments": string(argsOrEmpty(c.Args))}})
			}
			if t := msg.Text(); t != "" || len(calls) == 0 {
				out["content"] = t
			}
			if len(calls) > 0 {
				out["tool_calls"] = calls
			}
			msgs = append(msgs, out)
		case ai.RoleTool:
			for _, p := range msg.Parts {
				if r, ok := p.(ai.ToolResult); ok {
					msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": r.CallID, "content": string(r.Output)})
				}
			}
		}
	}
	body["messages"] = msgs
	var tools []any
	for _, t := range req.Tools {
		if h, ok := t.(ai.HostedTool); ok {
			return nil, wire.HostedError(m.c.name, h)
		}
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": t.Name(), "description": t.Description(), "parameters": schemaOrObject(t.InputSchema())}})
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if tc := toolChoice(req.ToolChoice, true); tc != nil {
		body["tool_choice"] = tc
	}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if r := req.Reasoning; r != nil && r.Effort != "" {
		body["reasoning_effort"] = r.Effort
	}
	if req.Output != nil {
		s, err := schema.Transform(req.Output.JSON, "openai")
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ai.ErrInvalidRequest, err)
		}
		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": req.Output.Name, "schema": json.RawMessage(s), "strict": true}}
	}
	if stream {
		body["stream"] = true
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	wire.Merge(body, req.Provider[m.c.name])
	return body, nil
}

type chatUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *chatUsage) usage() ai.Usage {
	if u == nil {
		return ai.Usage{}
	}
	return ai.Usage{Input: u.PromptTokens, Output: u.CompletionTokens, CacheRead: u.PromptTokensDetails.CachedTokens, Reasoning: u.CompletionTokensDetails.ReasoningTokens}
}

type chatToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content          *string        `json:"content"`
			Refusal          *string        `json:"refusal"`
			ReasoningContent string         `json:"reasoning_content"`
			ToolCalls        []chatToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

func chatFinish(r string) ai.FinishReason {
	switch r {
	case "stop", "":
		return ai.FinishStop
	case "length":
		return ai.FinishLength
	case "tool_calls", "function_call":
		return ai.FinishToolCalls
	case "content_filter":
		return ai.FinishContentFilter
	}
	return ai.FinishOther
}

func (m *Model) chatGenerate(ctx context.Context, req *ai.Request) (*ai.Response, error) {
	body, err := m.chatBody(req, false)
	if err != nil {
		return nil, err
	}
	res, err := m.c.post(ctx, "/chat/completions", m.id, body)
	if err != nil {
		return nil, err
	}
	var cr chatResponse
	raw, err := wire.DecodeJSON(res, &cr)
	if err != nil {
		return nil, err
	}
	if len(cr.Choices) == 0 {
		return nil, fmt.Errorf("openai: response has no choices: %w", wire.ErrNoBody)
	}
	ch := cr.Choices[0]
	msg := ai.Message{Role: ai.RoleAssistant}
	if ch.Message.ReasoningContent != "" {
		msg.Parts = append(msg.Parts, ai.Reasoning{Text: ch.Message.ReasoningContent})
	}
	if ch.Message.Content != nil && *ch.Message.Content != "" {
		msg.Parts = append(msg.Parts, ai.Text{Text: *ch.Message.Content})
	}
	if ch.Message.Refusal != nil && *ch.Message.Refusal != "" {
		msg.Parts = append(msg.Parts, ai.Text{Text: *ch.Message.Refusal})
	}
	for _, c := range ch.Message.ToolCalls {
		msg.Parts = append(msg.Parts, ai.ToolCall{ID: c.ID, Name: c.Function.Name, Args: wire.ArgsJSON(c.Function.Arguments)})
	}
	finish := chatFinish(ch.FinishReason)
	if ch.Message.Refusal != nil && *ch.Message.Refusal != "" {
		finish = ai.FinishContentFilter
	}
	return &ai.Response{Message: msg, FinishReason: finish, Usage: cr.Usage.usage(), Raw: raw}, nil
}

func (m *Model) chatStream(ctx context.Context, req *ai.Request) iter.Seq2[ai.Event, error] {
	return func(yield func(ai.Event, error) bool) {
		body, err := m.chatBody(req, true)
		if err != nil {
			yield(nil, err)
			return
		}
		res, err := m.c.post(ctx, "/chat/completions", m.id, body)
		if err != nil {
			yield(nil, err)
			return
		}
		defer res.Body.Close()
		var (
			text, think strings.Builder
			calls       []*ai.ToolCall
			args        []*strings.Builder
			finish      string
			usage       ai.Usage
		)
		closeCalls := func() bool {
			for i, c := range calls {
				c.Args = wire.ArgsJSON(args[i].String())
				if !yield(ai.ToolCallEnd{Call: *c}, nil) {
					return false
				}
			}
			return true
		}
		for ev, err := range wire.Events(res.Body) {
			if err != nil {
				yield(nil, err)
				return
			}
			if ev.Data == "[DONE]" {
				break
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content          string         `json:"content"`
						ReasoningContent string         `json:"reasoning_content"`
						Reasoning        string         `json:"reasoning"`
						ToolCalls        []chatToolCall `json:"tool_calls"`
					} `json:"delta"`
					FinishReason *string `json:"finish_reason"`
				} `json:"choices"`
				Usage *chatUsage `json:"usage"`
				Error *struct {
					Message string          `json:"message"`
					Type    string          `json:"type"`
					Code    json.RawMessage `json:"code"`
				} `json:"error"`
			}
			if json.Unmarshal([]byte(ev.Data), &chunk) != nil {
				continue
			}
			if chunk.Error != nil {
				code := strings.Trim(string(chunk.Error.Code), `"`)
				if code == "" || code == "null" {
					code = chunk.Error.Type
				}
				yield(nil, wire.StreamError(m.c.name, m.id, code, chunk.Error.Message))
				return
			}
			if chunk.Usage != nil {
				usage = chunk.Usage.usage()
			}
			for _, ch := range chunk.Choices {
				d := ch.Delta
				if r := d.ReasoningContent + d.Reasoning; r != "" {
					think.WriteString(r)
					if !yield(ai.ReasoningDelta{Text: r}, nil) {
						return
					}
				}
				if d.Content != "" {
					text.WriteString(d.Content)
					if !yield(ai.TextDelta{Text: d.Content}, nil) {
						return
					}
				}
				for _, tc := range d.ToolCalls {
					for tc.Index >= len(calls) {
						calls = append(calls, &ai.ToolCall{})
						args = append(args, &strings.Builder{})
					}
					c := calls[tc.Index]
					if c.ID == "" && tc.ID != "" {
						c.ID, c.Name = tc.ID, tc.Function.Name
						if !yield(ai.ToolCallStart{ID: c.ID, Name: c.Name}, nil) {
							return
						}
					}
					if tc.Function.Arguments != "" {
						args[tc.Index].WriteString(tc.Function.Arguments)
						if !yield(ai.ToolCallDelta{ID: c.ID, Args: tc.Function.Arguments}, nil) {
							return
						}
					}
				}
				if ch.FinishReason != nil {
					finish = *ch.FinishReason
				}
			}
		}
		if !closeCalls() {
			return
		}
		msg := ai.Message{Role: ai.RoleAssistant}
		if think.Len() > 0 {
			msg.Parts = append(msg.Parts, ai.Reasoning{Text: think.String()})
		}
		if text.Len() > 0 {
			msg.Parts = append(msg.Parts, ai.Text{Text: text.String()})
		}
		for _, c := range calls {
			msg.Parts = append(msg.Parts, *c)
		}
		yield(ai.Finish{Response: &ai.Response{Message: msg, FinishReason: chatFinish(finish), Usage: usage}}, nil)
	}
}
