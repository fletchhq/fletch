package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fletchhq/fletch/ai"
)

// The JSON forms of messages and events, used by stores, event logs, and
// pubsub. Each part and event is an object with a "type" tag.

type wirePart struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	URL       string          `json:"url,omitempty"`
	Data      []byte          `json:"data,omitempty"`
	MIMEType  string          `json:"mime_type,omitempty"`
	Name      string          `json:"name,omitempty"`
	FileID    string          `json:"file_id,omitempty"`
	ID        string          `json:"id,omitempty"`
	Args      json.RawMessage `json:"args,omitempty"`
	Hosted    bool            `json:"hosted,omitempty"`
	Signature string          `json:"signature,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Redacted  string          `json:"redacted,omitempty"`
}

type wireMessage struct {
	Role  ai.Role    `json:"role"`
	Parts []wirePart `json:"parts"`
}

func partToWire(p ai.Part) (wirePart, error) {
	switch x := p.(type) {
	case ai.Text:
		return wirePart{Type: "text", Text: x.Text}, nil
	case ai.Image:
		return wirePart{Type: "image", URL: x.URL, Data: x.Data, MIMEType: x.MIMEType}, nil
	case ai.File:
		return wirePart{Type: "file", Name: x.Name, MIMEType: x.MIMEType, URL: x.URL, FileID: x.FileID, Data: x.Data}, nil
	case ai.Audio:
		return wirePart{Type: "audio", Data: x.Data, MIMEType: x.MIMEType}, nil
	case ai.ToolCall:
		return wirePart{Type: "tool_call", ID: x.ID, Name: x.Name, Args: rawJSON(x.Args), Hosted: x.Hosted, Signature: x.Signature}, nil
	case ai.ToolResult:
		return wirePart{Type: "tool_result", CallID: x.CallID, Name: x.Name, Output: rawJSON(x.Output), IsError: x.IsError}, nil
	case ai.Reasoning:
		return wirePart{Type: "reasoning", Text: x.Text, Signature: x.Signature, Redacted: x.Redacted}, nil
	}
	return wirePart{}, fmt.Errorf("agent: cannot encode message part %T", p)
}

func partFromWire(w wirePart) (ai.Part, error) {
	switch w.Type {
	case "text":
		return ai.Text{Text: w.Text}, nil
	case "image":
		return ai.Image{URL: w.URL, Data: w.Data, MIMEType: w.MIMEType}, nil
	case "file":
		return ai.File{Name: w.Name, MIMEType: w.MIMEType, URL: w.URL, FileID: w.FileID, Data: w.Data}, nil
	case "audio":
		return ai.Audio{Data: w.Data, MIMEType: w.MIMEType}, nil
	case "tool_call":
		return ai.ToolCall{ID: w.ID, Name: w.Name, Args: w.Args, Hosted: w.Hosted, Signature: w.Signature}, nil
	case "tool_result":
		return ai.ToolResult{CallID: w.CallID, Name: w.Name, Output: w.Output, IsError: w.IsError}, nil
	case "reasoning":
		return ai.Reasoning{Text: w.Text, Signature: w.Signature, Redacted: w.Redacted}, nil
	}
	return nil, fmt.Errorf("agent: unknown message part type %q", w.Type)
}

// rawJSON returns b when it is valid JSON, and b as a JSON string otherwise,
// so a malformed tool argument still round-trips.
func rawJSON(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	if json.Valid(b) {
		return b
	}
	s, _ := json.Marshal(string(b))
	return s
}

func messageToWire(m ai.Message) (wireMessage, error) {
	w := wireMessage{Role: m.Role, Parts: make([]wirePart, 0, len(m.Parts))}
	for _, p := range m.Parts {
		wp, err := partToWire(p)
		if err != nil {
			return w, err
		}
		w.Parts = append(w.Parts, wp)
	}
	return w, nil
}

func messageFromWire(w wireMessage) (ai.Message, error) {
	m := ai.Message{Role: w.Role}
	for _, wp := range w.Parts {
		p, err := partFromWire(wp)
		if err != nil {
			return m, err
		}
		m.Parts = append(m.Parts, p)
	}
	return m, nil
}

// MarshalMessage encodes m as JSON.
func MarshalMessage(m ai.Message) ([]byte, error) {
	w, err := messageToWire(m)
	if err != nil {
		return nil, err
	}
	return json.Marshal(w)
}

// UnmarshalMessage decodes a message encoded by MarshalMessage.
func UnmarshalMessage(b []byte) (ai.Message, error) {
	var w wireMessage
	if err := json.Unmarshal(b, &w); err != nil {
		return ai.Message{}, err
	}
	return messageFromWire(w)
}

type wireUsage struct {
	Input      int `json:"input,omitempty"`
	Output     int `json:"output,omitempty"`
	CacheRead  int `json:"cache_read,omitempty"`
	CacheWrite int `json:"cache_write,omitempty"`
	Reasoning  int `json:"reasoning,omitempty"`
}

func usageToWire(u ai.Usage) wireUsage {
	return wireUsage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Reasoning: u.Reasoning}
}

func (w wireUsage) usage() ai.Usage {
	return ai.Usage{Input: w.Input, Output: w.Output, CacheRead: w.CacheRead, CacheWrite: w.CacheWrite, Reasoning: w.Reasoning}
}

type wireStep struct {
	Index        int             `json:"index"`
	Provider     string          `json:"provider,omitempty"`
	Model        string          `json:"model,omitempty"`
	Message      wireMessage     `json:"message"`
	FinishReason ai.FinishReason `json:"finish_reason,omitempty"`
	Usage        wireUsage       `json:"usage"`
	ToolResults  []wirePart      `json:"tool_results,omitempty"`
	DurationMS   int64           `json:"duration_ms,omitempty"`
}

func stepToWire(s ai.StepResult) (wireStep, error) {
	m, err := messageToWire(s.Message)
	if err != nil {
		return wireStep{}, err
	}
	w := wireStep{Index: s.Index, Provider: s.Provider, Model: s.Model, Message: m, FinishReason: s.FinishReason, Usage: usageToWire(s.Usage), DurationMS: s.Duration.Milliseconds()}
	for _, r := range s.ToolResults {
		p, _ := partToWire(r)
		w.ToolResults = append(w.ToolResults, p)
	}
	return w, nil
}

func (w wireStep) step() (ai.StepResult, error) {
	m, err := messageFromWire(w.Message)
	if err != nil {
		return ai.StepResult{}, err
	}
	s := ai.StepResult{Index: w.Index, Provider: w.Provider, Model: w.Model, Message: m, FinishReason: w.FinishReason, Usage: w.Usage.usage(), Duration: time.Duration(w.DurationMS) * time.Millisecond}
	for _, p := range w.ToolResults {
		s.ToolResults = append(s.ToolResults, ai.ToolResult{CallID: p.CallID, Name: p.Name, Output: p.Output, IsError: p.IsError})
	}
	return s, nil
}

type wireApproval struct {
	ID   string          `json:"id"`
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args,omitempty"`
}

type wireResponse struct {
	Message      wireMessage     `json:"message"`
	FinishReason ai.FinishReason `json:"finish_reason,omitempty"`
	Usage        wireUsage       `json:"usage"`
	Steps        []wireStep      `json:"steps,omitempty"`
	Approvals    []wireApproval  `json:"approvals,omitempty"`
}

type wireEvent struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Args     string          `json:"args,omitempty"`
	Call     *wirePart       `json:"call,omitempty"`
	Result   *wirePart       `json:"result,omitempty"`
	Step     *wireStep       `json:"step,omitempty"`
	Approval *wireApproval   `json:"approval,omitempty"`
	From     string          `json:"from,omitempty"`
	To       string          `json:"to,omitempty"`
	Error    string          `json:"error,omitempty"`
	Response *wireResponse   `json:"response,omitempty"`
}

// MarshalEvent encodes e as JSON. A Finish keeps its response's message,
// steps, usage, and approvals, but not the provider's raw body.
func MarshalEvent(e ai.Event) ([]byte, error) {
	var w wireEvent
	switch x := e.(type) {
	case ai.TextDelta:
		w = wireEvent{Type: "text_delta", Text: x.Text}
	case ai.ReasoningDelta:
		w = wireEvent{Type: "reasoning_delta", Text: x.Text}
	case ai.ToolCallStart:
		w = wireEvent{Type: "tool_call_start", ID: x.ID, Name: x.Name}
	case ai.ToolCallDelta:
		w = wireEvent{Type: "tool_call_delta", ID: x.ID, Args: x.Args}
	case ai.ToolCallEnd:
		p, _ := partToWire(x.Call)
		w = wireEvent{Type: "tool_call_end", Call: &p}
	case ai.ToolResult:
		p, _ := partToWire(x)
		w = wireEvent{Type: "tool_result", Result: &p}
	case ai.StepFinish:
		s, err := stepToWire(x.Step)
		if err != nil {
			return nil, err
		}
		w = wireEvent{Type: "step_finish", Step: &s}
	case ai.ApprovalRequested:
		w = wireEvent{Type: "approval_requested", Approval: &wireApproval{ID: x.Request.ID, Tool: x.Request.Tool, Args: rawJSON(x.Request.Args)}}
	case ai.FailoverEvent:
		w = wireEvent{Type: "failover", From: x.From, To: x.To}
		if x.Err != nil {
			w.Error = x.Err.Error()
		}
	case ai.Finish:
		w = wireEvent{Type: "finish"}
		if x.Response != nil {
			r, err := responseToWire(x.Response)
			if err != nil {
				return nil, err
			}
			w.Response = r
		}
	default:
		return nil, fmt.Errorf("agent: cannot encode event %T", e)
	}
	return json.Marshal(w)
}

func responseToWire(res *ai.Response) (*wireResponse, error) {
	m, err := messageToWire(res.Message)
	if err != nil {
		return nil, err
	}
	r := &wireResponse{Message: m, FinishReason: res.FinishReason, Usage: usageToWire(res.Usage)}
	for _, s := range res.Steps {
		ws, err := stepToWire(s)
		if err != nil {
			return nil, err
		}
		r.Steps = append(r.Steps, ws)
	}
	for _, a := range res.Approvals {
		r.Approvals = append(r.Approvals, wireApproval{ID: a.ID, Tool: a.Tool, Args: rawJSON(a.Args)})
	}
	return r, nil
}

func (w *wireResponse) response() (*ai.Response, error) {
	m, err := messageFromWire(w.Message)
	if err != nil {
		return nil, err
	}
	r := &ai.Response{Message: m, FinishReason: w.FinishReason, Usage: w.Usage.usage()}
	for _, ws := range w.Steps {
		s, err := ws.step()
		if err != nil {
			return nil, err
		}
		r.Steps = append(r.Steps, s)
	}
	for _, a := range w.Approvals {
		r.Approvals = append(r.Approvals, ai.ApprovalRequest{ID: a.ID, Tool: a.Tool, Args: a.Args})
	}
	return r, nil
}

// UnmarshalEvent decodes an event encoded by MarshalEvent. A failover's
// error comes back as a plain error with the same text.
func UnmarshalEvent(b []byte) (ai.Event, error) {
	var w wireEvent
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, err
	}
	switch w.Type {
	case "text_delta":
		return ai.TextDelta{Text: w.Text}, nil
	case "reasoning_delta":
		return ai.ReasoningDelta{Text: w.Text}, nil
	case "tool_call_start":
		return ai.ToolCallStart{ID: w.ID, Name: w.Name}, nil
	case "tool_call_delta":
		return ai.ToolCallDelta{ID: w.ID, Args: w.Args}, nil
	case "tool_call_end":
		if w.Call == nil {
			break
		}
		return ai.ToolCallEnd{Call: ai.ToolCall{ID: w.Call.ID, Name: w.Call.Name, Args: w.Call.Args, Hosted: w.Call.Hosted, Signature: w.Call.Signature}}, nil
	case "tool_result":
		if w.Result == nil {
			break
		}
		return ai.ToolResult{CallID: w.Result.CallID, Name: w.Result.Name, Output: w.Result.Output, IsError: w.Result.IsError}, nil
	case "step_finish":
		if w.Step == nil {
			break
		}
		s, err := w.Step.step()
		if err != nil {
			return nil, err
		}
		return ai.StepFinish{Step: s}, nil
	case "approval_requested":
		if w.Approval == nil {
			break
		}
		return ai.ApprovalRequested{Request: ai.ApprovalRequest{ID: w.Approval.ID, Tool: w.Approval.Tool, Args: w.Approval.Args}}, nil
	case "failover":
		e := ai.FailoverEvent{From: w.From, To: w.To}
		if w.Error != "" {
			e.Err = errors.New(w.Error)
		}
		return e, nil
	case "finish":
		if w.Response == nil {
			return ai.Finish{}, nil
		}
		r, err := w.Response.response()
		if err != nil {
			return nil, err
		}
		return ai.Finish{Response: r}, nil
	}
	return nil, fmt.Errorf("agent: cannot decode event of type %q", w.Type)
}
