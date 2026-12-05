package openai

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"iter"
	"strings"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/internal/wire"
	"github.com/fletchhq/fletch/ai/schema"
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func (m *Model) responsesBody(req *ai.Request, stream bool) (map[string]any, error) {
	body := map[string]any{"model": m.id}
	system := req.System
	var input []any
	for _, msg := range req.Messages {
		switch msg.Role {
		case ai.RoleSystem:
			system = joinNonEmpty(system, msg.Text())
		case ai.RoleUser:
			content, err := userContent(msg.Parts)
			if err != nil {
				return nil, err
			}
			input = append(input, map[string]any{"role": "user", "content": content})
		case ai.RoleAssistant:
			var text strings.Builder
			flushText := func() {
				if text.Len() > 0 {
					input = append(input, map[string]any{"role": "assistant", "content": text.String()})
					text.Reset()
				}
			}
			for _, p := range msg.Parts {
				switch x := p.(type) {
				case ai.Text:
					text.WriteString(x.Text)
				case ai.ToolCall:
					flushText()
					if x.Hosted {
						if json.Valid(x.Args) && len(x.Args) > 0 && x.Args[0] == '{' {
							input = append(input, json.RawMessage(x.Args))
						}
						continue
					}
					input = append(input, map[string]any{"type": "function_call", "call_id": x.ID, "name": x.Name, "arguments": string(argsOrEmpty(x.Args))})
				case ai.ToolResult:
					flushText()
					if json.Valid(x.Output) && len(x.Output) > 0 && x.Output[0] == '{' {
						input = append(input, json.RawMessage(x.Output))
					}
				}
			}
			flushText()
		case ai.RoleTool:
			for _, p := range msg.Parts {
				if r, ok := p.(ai.ToolResult); ok {
					input = append(input, map[string]any{"type": "function_call_output", "call_id": r.CallID, "output": string(r.Output)})
				}
			}
		}
	}
	if system != "" {
		body["instructions"] = system
	}
	body["input"] = input
	tools, err := m.responsesTools(req)
	if err != nil {
		return nil, err
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if tc := toolChoice(req.ToolChoice, false); tc != nil {
		body["tool_choice"] = tc
	}
	if req.MaxTokens > 0 {
		body["max_output_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if r := req.Reasoning; r != nil && r.Effort != "" {
		body["reasoning"] = map[string]any{"effort": r.Effort, "summary": "auto"}
	}
	if req.Output != nil {
		s, err := schema.Transform(req.Output.JSON, "openai")
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ai.ErrInvalidRequest, err)
		}
		body["text"] = map[string]any{"format": map[string]any{"type": "json_schema", "name": req.Output.Name, "schema": json.RawMessage(s), "strict": true}}
	}
	if stream {
		body["stream"] = true
	}
	wire.Merge(body, req.Provider[m.c.name])
	return body, nil
}

func joinNonEmpty(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "\n\n" + b
}

func argsOrEmpty(a json.RawMessage) json.RawMessage {
	if len(a) == 0 {
		return json.RawMessage("{}")
	}
	return a
}

func userContent(parts []ai.Part) ([]any, error) {
	var out []any
	for _, p := range parts {
		switch x := p.(type) {
		case ai.Text:
			out = append(out, map[string]any{"type": "input_text", "text": x.Text})
		case ai.Image:
			url := x.URL
			if url == "" {
				url = dataURL(cmp.Or(x.MIMEType, "image/png"), x.Data)
			}
			out = append(out, map[string]any{"type": "input_image", "image_url": url})
		case ai.File:
			f := map[string]any{"type": "input_file"}
			switch {
			case x.FileID != "":
				f["file_id"] = x.FileID
			case x.URL != "":
				f["file_url"] = x.URL
			default:
				f["filename"] = cmp.Or(x.Name, "file")
				f["file_data"] = dataURL(cmp.Or(x.MIMEType, "application/pdf"), x.Data)
			}
			out = append(out, f)
		case ai.Audio:
			return nil, fmt.Errorf("%w: the Responses API takes no audio input; use Compatible or WithChatCompletions", ai.ErrInvalidRequest)
		}
	}
	return out, nil
}

func toolChoice(tc ai.ToolChoice, chat bool) any {
	switch tc {
	case ai.ToolAuto:
		return nil
	case ai.ToolNone, ai.ToolRequired:
		return string(tc)
	}
	if chat {
		return map[string]any{"type": "function", "function": map[string]any{"name": string(tc)}}
	}
	return map[string]any{"type": "function", "name": string(tc)}
}

func (m *Model) responsesTools(req *ai.Request) ([]any, error) {
	var out []any
	deferred := false
	for _, t := range req.Tools {
		if h, ok := t.(ai.HostedTool); ok {
			hh, mine := h.(*hosted)
			if !mine || m.c.name != "openai" {
				return nil, wire.HostedError(m.c.name, h)
			}
			out = append(out, hh.spec)
			continue
		}
		fn := map[string]any{"type": "function", "name": t.Name(), "description": t.Description(), "parameters": schemaOrObject(t.InputSchema()), "strict": false}
		if d, ok := t.(ai.ToolDeferred); ok && d.Deferred() && req.DeferTools {
			fn["defer_loading"] = true
			deferred = true
		}
		out = append(out, fn)
	}
	if deferred {
		out = append(out, map[string]any{"type": "tool_search"})
	}
	return out, nil
}

func schemaOrObject(s json.RawMessage) json.RawMessage {
	if len(s) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return s
}

type respUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (u respUsage) usage() ai.Usage {
	return ai.Usage{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.InputTokensDetails.CachedTokens, Reasoning: u.OutputTokensDetails.ReasoningTokens}
}

type respItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

type respBody struct {
	Status            string                   `json:"status"`
	IncompleteDetails *struct{ Reason string } `json:"incomplete_details"`
	Error             *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Output []json.RawMessage `json:"output"`
	Usage  respUsage         `json:"usage"`
}

func (m *Model) parseResponse(raw []byte) (*ai.Response, error) {
	var b respBody
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("openai: decode response: %w", err)
	}
	if b.Status == "failed" && b.Error != nil {
		return nil, wire.StreamError(m.c.name, m.id, b.Error.Code, b.Error.Message)
	}
	msg := ai.Message{Role: ai.RoleAssistant}
	refused := false
	for _, it := range b.Output {
		var item respItem
		if err := json.Unmarshal(it, &item); err != nil {
			return nil, fmt.Errorf("openai: decode output item: %w", err)
		}
		switch item.Type {
		case "message":
			for _, c := range item.Content {
				switch c.Type {
				case "output_text":
					msg.Parts = append(msg.Parts, ai.Text{Text: c.Text})
				case "refusal":
					refused = true
					msg.Parts = append(msg.Parts, ai.Text{Text: c.Refusal})
				}
			}
		case "function_call":
			msg.Parts = append(msg.Parts, ai.ToolCall{ID: item.CallID, Name: item.Name, Args: wire.ArgsJSON(item.Arguments)})
		case "reasoning":
			var sb strings.Builder
			for _, s := range item.Summary {
				sb.WriteString(s.Text)
			}
			if sb.Len() > 0 {
				msg.Parts = append(msg.Parts, ai.Reasoning{Text: sb.String()})
			}
		default:
			msg.Parts = append(msg.Parts, ai.ToolCall{ID: item.ID, Name: item.Type, Args: append(json.RawMessage(nil), it...), Hosted: true})
		}
	}
	finish := ai.FinishStop
	switch {
	case len(msg.ToolCalls()) > 0 && hasClientCall(msg):
		finish = ai.FinishToolCalls
	case refused:
		finish = ai.FinishContentFilter
	case b.Status == "incomplete" && b.IncompleteDetails != nil:
		switch b.IncompleteDetails.Reason {
		case "max_output_tokens":
			finish = ai.FinishLength
		case "content_filter":
			finish = ai.FinishContentFilter
		default:
			finish = ai.FinishOther
		}
	}
	return &ai.Response{Message: msg, FinishReason: finish, Usage: b.Usage.usage(), Raw: raw}, nil
}

func hasClientCall(m ai.Message) bool {
	for _, c := range m.ToolCalls() {
		if !c.Hosted {
			return true
		}
	}
	return false
}

func (m *Model) responsesGenerate(ctx context.Context, req *ai.Request) (*ai.Response, error) {
	body, err := m.responsesBody(req, false)
	if err != nil {
		return nil, err
	}
	res, err := m.c.post(ctx, "/responses", m.id, body)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if _, err := wire.DecodeJSON(res, &raw); err != nil {
		return nil, err
	}
	return m.parseResponse(raw)
}

func (m *Model) responsesStream(ctx context.Context, req *ai.Request) iter.Seq2[ai.Event, error] {
	return func(yield func(ai.Event, error) bool) {
		body, err := m.responsesBody(req, true)
		if err != nil {
			yield(nil, err)
			return
		}
		res, err := m.c.post(ctx, "/responses", m.id, body)
		if err != nil {
			yield(nil, err)
			return
		}
		defer res.Body.Close()
		callOf := map[string]string{} // item ID -> call ID
		for ev, err := range wire.Events(res.Body) {
			if err != nil {
				yield(nil, err)
				return
			}
			var x struct {
				Type     string          `json:"type"`
				Delta    string          `json:"delta"`
				ItemID   string          `json:"item_id"`
				Item     json.RawMessage `json:"item"`
				Response json.RawMessage `json:"response"`
				Code     string          `json:"code"`
				Message  string          `json:"message"`
			}
			if ev.Data == "" || json.Unmarshal([]byte(ev.Data), &x) != nil {
				continue
			}
			var out ai.Event
			switch x.Type {
			case "response.output_text.delta":
				out = ai.TextDelta{Text: x.Delta}
			case "response.reasoning_summary_text.delta":
				out = ai.ReasoningDelta{Text: x.Delta}
			case "response.output_item.added":
				var item respItem
				if json.Unmarshal(x.Item, &item) == nil && item.Type == "function_call" {
					callOf[item.ID] = item.CallID
					out = ai.ToolCallStart{ID: item.CallID, Name: item.Name}
				}
			case "response.function_call_arguments.delta":
				out = ai.ToolCallDelta{ID: callOf[x.ItemID], Args: x.Delta}
			case "response.output_item.done":
				var item respItem
				if json.Unmarshal(x.Item, &item) == nil && item.Type == "function_call" {
					out = ai.ToolCallEnd{Call: ai.ToolCall{ID: item.CallID, Name: item.Name, Args: wire.ArgsJSON(item.Arguments)}}
				}
			case "response.completed", "response.incomplete", "response.failed":
				r, err := m.parseResponse(x.Response)
				if err != nil {
					yield(nil, err)
					return
				}
				yield(ai.Finish{Response: r}, nil)
				return
			case "error":
				yield(nil, wire.StreamError(m.c.name, m.id, x.Code, x.Message))
				return
			}
			if out != nil && !yield(out, nil) {
				return
			}
		}
		yield(nil, fmt.Errorf("openai: stream ended without response.completed: %w", wire.ErrNoBody))
	}
}
