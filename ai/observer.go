package ai

import (
	"context"
	"encoding/json"
	"time"
)

// Observer is told about each run, step, and tool call, for tracing,
// metrics, and the dev dashboard. Prompt, answer, and tool input and output
// fields are empty unless the run has WithContentCapture, and then they
// have passed every Redact middleware.
type Observer interface {
	StartRun(ctx context.Context, r RunInfo) (context.Context, func(RunEnd))
	StartStep(ctx context.Context, s StepInfo) (context.Context, func(StepEnd))
	StartTool(ctx context.Context, t ToolInfo) (context.Context, func(ToolEnd))
	Notice(ctx context.Context, n Notice)
}

// The operations a run reports in RunInfo.Operation.
const (
	OpGenerateText   = "generate_text"
	OpStreamText     = "stream_text"
	OpGenerateObject = "generate_object"
	OpStreamObject   = "stream_object"
)

// RunInfo describes a run as it starts.
type RunInfo struct {
	RunID     string
	Operation string
	Provider  string
	Model     string
	Meta      map[string]string
	Start     time.Time
}

// RunEnd describes a finished run.
type RunEnd struct {
	Usage        Usage
	Steps        int
	FinishReason FinishReason
	// Output is the final answer text, with content capture only.
	Output   string
	Err      error
	Duration time.Duration
}

// StepInfo describes a model call as it starts, after middleware has
// chosen its model and request.
type StepInfo struct {
	RunID       string
	Index       int
	Provider    string
	Model       string
	Tools       []string
	MaxTokens   int
	Temperature *float64
	// System and Messages are the prompt, with content capture only.
	System   string
	Messages []Message
	Meta     map[string]string
}

// StepEnd describes a finished model call. Provider and Model name the
// model that answered, which differs from StepInfo after a failover.
type StepEnd struct {
	Provider     string
	Model        string
	Usage        Usage
	FinishReason FinishReason
	// Output is the answer, with content capture only.
	Output   *Message
	Err      error
	Duration time.Duration
}

// ToolInfo describes a tool call as it starts.
type ToolInfo struct {
	RunID  string
	Step   int
	CallID string
	Name   string
	// Args are the arguments, with content capture only.
	Args json.RawMessage
}

// ToolEnd describes a finished tool call.
type ToolEnd struct {
	// Output is the result, with content capture only.
	Output   json.RawMessage
	IsError  bool
	Err      error
	Duration time.Duration
}

// NoticeKind names a Notice.
type NoticeKind string

// The notice kinds.
const (
	NoticeFailover         NoticeKind = "failover"
	NoticeGuardrail        NoticeKind = "guardrail"
	NoticeApproval         NoticeKind = "approval_requested"
	NoticeApprovalResolved NoticeKind = "approval_resolved"
	NoticeStopped          NoticeKind = "stopped"
	NoticeRepair           NoticeKind = "repair"
)

// Notice is a run event that is not a span: a failover, a guardrail trip,
// an approval, a stop, or a repair turn.
type Notice struct {
	RunID string
	Kind  NoticeKind
	Step  int
	// From and To are set for failovers.
	From, To string
	// Approval is set for approval notices; its Args only with content
	// capture.
	Approval *ApprovalRequest
	// Approved is the decision of an approval_resolved notice.
	Approved bool
	Reason   string
	Err      error
}

type observers []Observer

func (os observers) StartRun(ctx context.Context, r RunInfo) (context.Context, func(RunEnd)) {
	ends := make([]func(RunEnd), 0, len(os))
	for _, o := range os {
		var end func(RunEnd)
		ctx, end = o.StartRun(ctx, r)
		ends = append(ends, end)
	}
	return ctx, func(e RunEnd) {
		for i := len(ends) - 1; i >= 0; i-- {
			ends[i](e)
		}
	}
}

func (os observers) StartStep(ctx context.Context, s StepInfo) (context.Context, func(StepEnd)) {
	ends := make([]func(StepEnd), 0, len(os))
	for _, o := range os {
		var end func(StepEnd)
		ctx, end = o.StartStep(ctx, s)
		ends = append(ends, end)
	}
	return ctx, func(e StepEnd) {
		for i := len(ends) - 1; i >= 0; i-- {
			ends[i](e)
		}
	}
}

func (os observers) StartTool(ctx context.Context, t ToolInfo) (context.Context, func(ToolEnd)) {
	ends := make([]func(ToolEnd), 0, len(os))
	for _, o := range os {
		var end func(ToolEnd)
		ctx, end = o.StartTool(ctx, t)
		ends = append(ends, end)
	}
	return ctx, func(e ToolEnd) {
		for i := len(ends) - 1; i >= 0; i-- {
			ends[i](e)
		}
	}
}

func (os observers) Notice(ctx context.Context, n Notice) {
	for _, o := range os {
		o.Notice(ctx, n)
	}
}
