// Package ai is the provider-neutral core of the Fletch AI SDK: messages,
// the Model contract, tools, structured output, failover, per-step
// middleware, and observers. It needs only the standard library; provider
// drivers live in their own modules (ai/openai, ai/anthropic, ai/gemini).
package ai

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"time"

	"github.com/fletchhq/fletch/ai/schema"
)

// Model is one model of one provider.
//
// Stream yields content events in order and ends with exactly one Finish
// that carries the whole response, the same value Generate returns. An
// error ends the sequence.
type Model interface {
	// Provider names the provider, such as "openai" or "anthropic".
	Provider() string
	// ID is the provider's model ID.
	ID() string
	Generate(ctx context.Context, req *Request) (*Response, error)
	Stream(ctx context.Context, req *Request) iter.Seq2[Event, error]
}

// Request is one call to a model.
type Request struct {
	System     string
	Messages   []Message
	Tools      []Tool
	ToolChoice ToolChoice
	// Output asks for JSON matching the schema; nil asks for text.
	Output      *schema.Schema
	MaxTokens   int
	Temperature *float64
	// Reasoning sets the thinking effort or budget. Drivers that cannot
	// reason ignore it.
	Reasoning *ReasoningOptions
	// Cache marks prompt-cache breakpoints. Drivers without explicit
	// prompt caching ignore it.
	Cache CachePolicy
	// DeferTools asks the driver to load ToolDeferred tools through the
	// provider's native tool search. The run sets it when the model
	// implements NativeToolSearch and the deferred tools pass the
	// threshold.
	DeferTools bool
	// Provider holds provider-specific request fields, keyed by
	// Model.Provider(). A driver merges its entry into the request body.
	Provider map[string]map[string]any
}

// Clone returns a copy of r whose slices and maps can be changed without
// changing r.
func (r *Request) Clone() *Request {
	c := *r
	c.Messages = append([]Message(nil), r.Messages...)
	c.Tools = append([]Tool(nil), r.Tools...)
	if r.Provider != nil {
		c.Provider = make(map[string]map[string]any, len(r.Provider))
		for k, v := range r.Provider {
			c.Provider[k] = v
		}
	}
	return &c
}

// ToolChoice says whether the model must call a tool: ToolAuto (the zero
// value), ToolNone, ToolRequired, or the name of the one tool to call.
type ToolChoice string

// The tool choices that are not a tool name.
const (
	ToolAuto     ToolChoice = ""
	ToolNone     ToolChoice = "none"
	ToolRequired ToolChoice = "required"
)

// ReasoningOptions sets how much a reasoning model thinks.
type ReasoningOptions struct {
	// Effort is "low", "medium", or "high" for providers that take an
	// effort level.
	Effort string
	// BudgetTokens caps thinking tokens for providers that take a budget.
	BudgetTokens int
}

// CachePolicy marks where a driver places prompt-cache breakpoints.
type CachePolicy uint8

// The cache breakpoints. Combine them with |.
const (
	CacheSystem CachePolicy = 1 << iota
	CacheTools
	// CacheHistory marks the last message, so the next turn reads the
	// whole conversation from cache.
	CacheHistory
)

// Role is who wrote a message.
type Role string

// The roles. A tool message carries ToolResult parts.
const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Message is one turn of a conversation.
type Message struct {
	Role  Role
	Parts []Part
}

// Text joins the message's Text parts.
func (m Message) Text() string {
	var b strings.Builder
	for _, p := range m.Parts {
		if t, ok := p.(Text); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

// ToolCalls lists the message's tool calls in order.
func (m Message) ToolCalls() []ToolCall {
	var out []ToolCall
	for _, p := range m.Parts {
		if c, ok := p.(ToolCall); ok {
			out = append(out, c)
		}
	}
	return out
}

// Part is one piece of a message: Text, Image, File, Audio, ToolCall,
// ToolResult, or Reasoning. The set is closed.
type Part interface{ isPart() }

// Text is plain text.
type Text struct{ Text string }

// Image is an image given by URL or by its bytes.
type Image struct {
	URL      string
	Data     []byte
	MIMEType string
}

// File is a document, such as a PDF, given by URL, provider file ID, or
// its bytes.
type File struct {
	Name     string
	MIMEType string
	URL      string
	// FileID is a file the provider already stores.
	FileID string
	Data   []byte
}

// Audio is audio input.
type Audio struct {
	Data     []byte
	MIMEType string
}

// ToolCall is a model's request to run a tool.
type ToolCall struct {
	ID   string
	Name string
	Args json.RawMessage
	// Hosted is true for a call the provider ran itself, such as web
	// search. The loop does not run it; drivers send it back unchanged.
	Hosted bool
	// Signature is provider data that must go back with the call, such as
	// a Gemini thought signature.
	Signature string
}

// ToolResult is the output of a tool call. It is both a message part and
// a stream event. In a tool message it answers a ToolCall; in an assistant
// message it is the result of a hosted call, and Output is the provider's
// own block, which its driver sends back unchanged.
type ToolResult struct {
	CallID  string
	Name    string
	Output  json.RawMessage
	IsError bool
}

// Reasoning is a model's visible thinking. Signature and Redacted carry
// provider data that must be sent back unchanged on the next turn.
type Reasoning struct {
	Text      string
	Signature string
	Redacted  string
}

func (Text) isPart()       {}
func (Image) isPart()      {}
func (File) isPart()       {}
func (Audio) isPart()      {}
func (ToolCall) isPart()   {}
func (ToolResult) isPart() {}
func (Reasoning) isPart()  {}

// FinishReason is why a model stopped.
type FinishReason string

// The finish reasons.
const (
	FinishStop          FinishReason = "stop"
	FinishLength        FinishReason = "length"
	FinishToolCalls     FinishReason = "tool_calls"
	FinishContentFilter FinishReason = "content_filter"
	// FinishApproval means a tool call waits for approval and no
	// Approver was set; Response.Approvals lists the calls.
	FinishApproval FinishReason = "approval"
	FinishOther    FinishReason = "other"
)

// Usage counts tokens. Input includes CacheRead and CacheWrite; Output
// includes Reasoning.
type Usage struct {
	Input      int
	Output     int
	CacheRead  int
	CacheWrite int
	Reasoning  int
}

// Add returns u plus v.
func (u Usage) Add(v Usage) Usage {
	return Usage{
		Input:      u.Input + v.Input,
		Output:     u.Output + v.Output,
		CacheRead:  u.CacheRead + v.CacheRead,
		CacheWrite: u.CacheWrite + v.CacheWrite,
		Reasoning:  u.Reasoning + v.Reasoning,
	}
}

// Total is Input plus Output.
func (u Usage) Total() int { return u.Input + u.Output }

// Response is a model's answer. From GenerateText it is the last step's
// answer with Usage summed over all steps and Steps listing each one.
type Response struct {
	Message      Message
	FinishReason FinishReason
	Usage        Usage
	Steps        []StepResult
	// Approvals lists the tool calls that wait for a decision when
	// FinishReason is FinishApproval.
	Approvals []ApprovalRequest
	// Raw is the provider's response body, when the driver keeps it.
	Raw json.RawMessage
}

// Text is the response message's text.
func (r *Response) Text() string { return r.Message.Text() }

// ToolCalls lists the tool calls of the response message.
func (r *Response) ToolCalls() []ToolCall { return r.Message.ToolCalls() }

// StepResult is one model call of a run and the tools it ran.
type StepResult struct {
	Index        int
	Provider     string
	Model        string
	Message      Message
	FinishReason FinishReason
	Usage        Usage
	ToolResults  []ToolResult
	Duration     time.Duration
}

// Prompt is the input of a generation: a Message or Messages.
type Prompt interface {
	promptMessages() []Message
}

// Messages is a conversation used as a prompt.
type Messages []Message

func (m Message) promptMessages() []Message  { return []Message{m} }
func (m Messages) promptMessages() []Message { return m }

// User returns a user message with text and any further parts.
func User(text string, parts ...Part) Message {
	return message(RoleUser, text, parts)
}

// Assistant returns an assistant message with text and any further parts.
func Assistant(text string, parts ...Part) Message {
	return message(RoleAssistant, text, parts)
}

// System returns a system message. Drivers move system messages into the
// provider's system field.
func System(text string) Message {
	return Message{Role: RoleSystem, Parts: []Part{Text{Text: text}}}
}

// ToolMessage returns a tool message with the results.
func ToolMessage(results ...ToolResult) Message {
	parts := make([]Part, len(results))
	for i, r := range results {
		parts[i] = r
	}
	return Message{Role: RoleTool, Parts: parts}
}

func message(role Role, text string, parts []Part) Message {
	var ps []Part
	if text != "" {
		ps = append(ps, Text{Text: text})
	}
	return Message{Role: role, Parts: append(ps, parts...)}
}
