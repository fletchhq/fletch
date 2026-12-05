package ai

import (
	"context"
	"encoding/json"
)

// Event is one item of a stream: TextDelta, ReasoningDelta, ToolCallStart,
// ToolCallDelta, ToolCallEnd, ToolResult, StepFinish, ApprovalRequested,
// FailoverEvent, or Finish. The set is closed.
type Event interface{ isEvent() }

// TextDelta is the next piece of the answer's text.
type TextDelta struct{ Text string }

// ReasoningDelta is the next piece of the model's visible thinking.
type ReasoningDelta struct{ Text string }

// ToolCallStart opens a tool call; its arguments follow as ToolCallDelta.
type ToolCallStart struct{ ID, Name string }

// ToolCallDelta is the next piece of a tool call's JSON arguments.
type ToolCallDelta struct{ ID, Args string }

// ToolCallEnd closes a tool call with its complete arguments.
type ToolCallEnd struct{ Call ToolCall }

// StepFinish ends one model call of a run.
type StepFinish struct{ Step StepResult }

// ApprovalRequested says a tool call waits for a decision.
type ApprovalRequested struct{ Request ApprovalRequest }

// FailoverEvent says a model failed with a failoverable error and the next
// one is tried.
type FailoverEvent struct {
	// From and To are "provider/model".
	From, To string
	Err      error
}

// Finish ends a stream with the whole response.
type Finish struct{ Response *Response }

func (TextDelta) isEvent()         {}
func (ReasoningDelta) isEvent()    {}
func (ToolCallStart) isEvent()     {}
func (ToolCallDelta) isEvent()     {}
func (ToolCallEnd) isEvent()       {}
func (ToolResult) isEvent()        {}
func (StepFinish) isEvent()        {}
func (ApprovalRequested) isEvent() {}
func (FailoverEvent) isEvent()     {}
func (Finish) isEvent()            {}

// isContent reports whether e carries model output, after which a stream
// can no longer fail over.
func isContent(e Event) bool {
	switch e.(type) {
	case TextDelta, ReasoningDelta, ToolCallStart, ToolCallDelta, ToolCallEnd:
		return true
	}
	return false
}

// ApprovalRequest is a tool call that waits for a person's decision.
type ApprovalRequest struct {
	// ID is unique per call; it is the tool call ID.
	ID   string
	Tool string
	Args json.RawMessage
}

// ApprovalDecision is the answer to an ApprovalRequest.
type ApprovalDecision struct {
	Approved bool
	// Reason is shown to the model when the call is rejected.
	Reason string
	// Args, when set, replace the call's arguments.
	Args json.RawMessage
}

// Approver decides tool calls that need approval, possibly by waiting for
// a person. Without one, a run stops with FinishApproval.
type Approver interface {
	Approve(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

// ApproverFunc adapts a function to Approver.
type ApproverFunc func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)

// Approve calls f.
func (f ApproverFunc) Approve(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	return f(ctx, req)
}

type emitKey struct{}

// withEmitter makes events from inside a model, such as failovers, reach
// the run that called it.
func withEmitter(ctx context.Context, fn func(context.Context, Event)) context.Context {
	return context.WithValue(ctx, emitKey{}, fn)
}

func emit(ctx context.Context, e Event) {
	if fn, ok := ctx.Value(emitKey{}).(func(context.Context, Event)); ok {
		fn(ctx, e)
	}
}
