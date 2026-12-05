// Package agui encodes an ai event stream as AG-UI protocol events over
// server-sent events, for CopilotKit and other AG-UI clients.
//
// It writes to a Sink, so it does not depend on any HTTP router; NewSink
// adapts an http.ResponseWriter.
package agui

import (
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"

	"github.com/fletchhq/fletch/ai"
)

// Sink receives server-sent events. An empty name is a plain data event.
type Sink interface {
	Event(name, data string) error
	Flush()
}

// Headers are the response headers of an AG-UI event stream.
var Headers = map[string]string{
	"Content-Type":      "text/event-stream",
	"Cache-Control":     "no-cache",
	"Connection":        "keep-alive",
	"X-Accel-Buffering": "no",
}

// NewSink sets Headers on w and returns a Sink that writes to it.
func NewSink(w http.ResponseWriter) Sink {
	for k, v := range Headers {
		w.Header().Set(k, v)
	}
	return &writerSink{w: w}
}

type writerSink struct{ w http.ResponseWriter }

func (s *writerSink) Event(name, data string) error {
	var b strings.Builder
	if name != "" {
		b.WriteString("event: " + name + "\n")
	}
	for _, line := range strings.Split(data, "\n") {
		b.WriteString("data: " + line + "\n")
	}
	b.WriteString("\n")
	_, err := io.WriteString(s.w, b.String())
	return err
}

func (s *writerSink) Flush() {
	if f, ok := s.w.(http.Flusher); ok {
		f.Flush()
	}
}

// Option configures Encode.
type Option func(*encoder)

// WithThreadID sets the threadId of RUN_STARTED and RUN_FINISHED.
func WithThreadID(id string) Option { return func(e *encoder) { e.threadID = id } }

// WithRunID sets the runId of RUN_STARTED and RUN_FINISHED.
func WithRunID(id string) Option { return func(e *encoder) { e.runID = id } }

type encoder struct {
	sink      Sink
	threadID  string
	runID     string
	part      int
	step      int
	inStep    bool
	textID    string
	thinkID   string
	open      map[string]bool
	interrupt []map[string]any
}

// approvalSchema is the response an interrupt for a tool call accepts:
// approve or reject, optionally replacing the arguments.
var approvalSchema = json.RawMessage(`{"type":"object","properties":{"approved":{"type":"boolean"},"reason":{"type":"string"},"editedArgs":{"type":"object","description":"Full replacement of the tool arguments."}},"required":["approved"]}`)

// Encode writes events to sink as AG-UI events, from RUN_STARTED to
// RUN_FINISHED, until the stream ends. A stream error is sent as RUN_ERROR
// and also returned. Tool calls that wait for approval end the run with an
// interrupt outcome, one tool_call interrupt per call; failovers are sent
// as CUSTOM events named "failover".
func Encode(sink Sink, events iter.Seq2[ai.Event, error], opts ...Option) error {
	e := &encoder{sink: sink, open: map[string]bool{}}
	for _, o := range opts {
		o(e)
	}
	if err := e.send(map[string]any{"type": "RUN_STARTED", "threadId": e.threadID, "runId": e.runID}); err != nil {
		return err
	}
	for ev, err := range events {
		if err != nil {
			if cerr := e.closeParts(); cerr != nil {
				return cerr
			}
			if serr := e.send(map[string]any{"type": "RUN_ERROR", "message": err.Error()}); serr != nil {
				return serr
			}
			return err
		}
		if err := e.event(ev); err != nil {
			return err
		}
	}
	return nil
}

func (e *encoder) send(ev map[string]any) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if err := e.sink.Event("", string(b)); err != nil {
		return err
	}
	e.sink.Flush()
	return nil
}

func (e *encoder) nextID(prefix string) string {
	e.part++
	return fmt.Sprintf("%s_%d", prefix, e.part)
}

func (e *encoder) stepName() string { return fmt.Sprintf("step_%d", e.step) }

func (e *encoder) openStep() error {
	if e.inStep {
		return nil
	}
	e.inStep = true
	return e.send(map[string]any{"type": "STEP_STARTED", "stepName": e.stepName()})
}

func (e *encoder) closeText() error {
	if e.textID == "" {
		return nil
	}
	id := e.textID
	e.textID = ""
	return e.send(map[string]any{"type": "TEXT_MESSAGE_END", "messageId": id})
}

func (e *encoder) closeThinking() error {
	if e.thinkID == "" {
		return nil
	}
	id := e.thinkID
	e.thinkID = ""
	if err := e.send(map[string]any{"type": "REASONING_MESSAGE_END", "messageId": id}); err != nil {
		return err
	}
	return e.send(map[string]any{"type": "REASONING_END", "messageId": id})
}

func (e *encoder) closeParts() error {
	if err := e.closeText(); err != nil {
		return err
	}
	return e.closeThinking()
}

func (e *encoder) event(ev ai.Event) error {
	switch x := ev.(type) {
	case ai.TextDelta:
		if x.Text == "" {
			return nil
		}
		if err := e.openStep(); err != nil {
			return err
		}
		if err := e.closeThinking(); err != nil {
			return err
		}
		if e.textID == "" {
			e.textID = e.nextID("msg")
			if err := e.send(map[string]any{"type": "TEXT_MESSAGE_START", "messageId": e.textID, "role": "assistant"}); err != nil {
				return err
			}
		}
		return e.send(map[string]any{"type": "TEXT_MESSAGE_CONTENT", "messageId": e.textID, "delta": x.Text})
	case ai.ReasoningDelta:
		if x.Text == "" {
			return nil
		}
		if err := e.openStep(); err != nil {
			return err
		}
		if err := e.closeText(); err != nil {
			return err
		}
		if e.thinkID == "" {
			e.thinkID = e.nextID("reasoning")
			if err := e.send(map[string]any{"type": "REASONING_START", "messageId": e.thinkID}); err != nil {
				return err
			}
			if err := e.send(map[string]any{"type": "REASONING_MESSAGE_START", "messageId": e.thinkID, "role": "reasoning"}); err != nil {
				return err
			}
		}
		return e.send(map[string]any{"type": "REASONING_MESSAGE_CONTENT", "messageId": e.thinkID, "delta": x.Text})
	case ai.ToolCallStart:
		if err := e.openStep(); err != nil {
			return err
		}
		if err := e.closeParts(); err != nil {
			return err
		}
		e.open[x.ID] = true
		return e.send(map[string]any{"type": "TOOL_CALL_START", "toolCallId": x.ID, "toolCallName": x.Name})
	case ai.ToolCallDelta:
		if x.Args == "" {
			return nil
		}
		return e.send(map[string]any{"type": "TOOL_CALL_ARGS", "toolCallId": x.ID, "delta": x.Args})
	case ai.ToolCallEnd:
		if err := e.openStep(); err != nil {
			return err
		}
		if err := e.closeParts(); err != nil {
			return err
		}
		if !e.open[x.Call.ID] {
			if err := e.send(map[string]any{"type": "TOOL_CALL_START", "toolCallId": x.Call.ID, "toolCallName": x.Call.Name}); err != nil {
				return err
			}
			if len(x.Call.Args) > 0 {
				if err := e.send(map[string]any{"type": "TOOL_CALL_ARGS", "toolCallId": x.Call.ID, "delta": string(x.Call.Args)}); err != nil {
					return err
				}
			}
		}
		delete(e.open, x.Call.ID)
		return e.send(map[string]any{"type": "TOOL_CALL_END", "toolCallId": x.Call.ID})
	case ai.ToolResult:
		return e.send(map[string]any{"type": "TOOL_CALL_RESULT", "messageId": "result_" + x.CallID, "toolCallId": x.CallID, "content": string(x.Output), "role": "tool"})
	case ai.StepFinish:
		if err := e.openStep(); err != nil {
			return err
		}
		if err := e.closeParts(); err != nil {
			return err
		}
		name := e.stepName()
		e.inStep = false
		e.step++
		return e.send(map[string]any{"type": "STEP_FINISHED", "stepName": name})
	case ai.ApprovalRequested:
		e.interrupt = append(e.interrupt, map[string]any{
			"id":             x.Request.ID,
			"reason":         "tool_call",
			"message":        "Approve the call to " + x.Request.Tool + "?",
			"toolCallId":     x.Request.ID,
			"responseSchema": approvalSchema,
			"metadata":       map[string]any{"ag-ui:tool-execution": "server", "toolName": x.Request.Tool, "args": rawOrNull(x.Request.Args)},
		})
		return nil
	case ai.FailoverEvent:
		value := map[string]any{"from": x.From, "to": x.To}
		if x.Err != nil {
			value["error"] = x.Err.Error()
		}
		return e.send(map[string]any{"type": "CUSTOM", "name": "failover", "value": value})
	case ai.Finish:
		if err := e.closeParts(); err != nil {
			return err
		}
		ev := map[string]any{"type": "RUN_FINISHED", "threadId": e.threadID, "runId": e.runID}
		if len(e.interrupt) > 0 {
			ev["outcome"] = map[string]any{"type": "interrupt", "interrupts": e.interrupt}
			e.interrupt = nil
		} else {
			ev["outcome"] = map[string]any{"type": "success"}
			if x.Response != nil {
				ev["result"] = map[string]any{
					"finishReason": x.Response.FinishReason,
					"usage":        map[string]int{"inputTokens": x.Response.Usage.Input, "outputTokens": x.Response.Usage.Output},
				}
			}
		}
		return e.send(ev)
	}
	return nil
}

func rawOrNull(b json.RawMessage) json.RawMessage {
	if len(b) == 0 || !json.Valid(b) {
		return json.RawMessage("null")
	}
	return b
}
