// Package vercel encodes an ai event stream as the Vercel AI SDK UI message
// stream (protocol v1), which useChat reads over server-sent events.
//
// It writes to a Sink, so it does not depend on any HTTP router; NewSink
// adapts an http.ResponseWriter.
package vercel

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

// Headers are the response headers the AI SDK client expects.
var Headers = map[string]string{
	"Content-Type":                  "text/event-stream",
	"Cache-Control":                 "no-cache",
	"Connection":                    "keep-alive",
	"X-Vercel-Ai-Ui-Message-Stream": "v1",
	"X-Accel-Buffering":             "no",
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

// WithMessageID sets the assistant message ID of the start chunk.
func WithMessageID(id string) Option { return func(e *encoder) { e.messageID = id } }

type encoder struct {
	sink      Sink
	messageID string
	part      int
	step      bool
	textID    string
	thinkID   string
	names     map[string]string
}

// Encode writes events to sink until the stream ends, then writes [DONE].
// A stream error is sent as an error chunk and also returned. Tool calls
// that wait for approval are sent as data-approval parts, and failovers as
// transient data-failover parts.
func Encode(sink Sink, events iter.Seq2[ai.Event, error], opts ...Option) error {
	e := &encoder{sink: sink, names: map[string]string{}}
	for _, o := range opts {
		o(e)
	}
	start := map[string]any{"type": "start"}
	if e.messageID != "" {
		start["messageId"] = e.messageID
	}
	if err := e.send(start); err != nil {
		return err
	}
	var streamErr error
	for ev, err := range events {
		if err != nil {
			streamErr = err
			break
		}
		if err := e.event(ev); err != nil {
			return err
		}
	}
	if streamErr != nil {
		if err := e.closeParts(); err != nil {
			return err
		}
		if err := e.send(map[string]any{"type": "error", "errorText": streamErr.Error()}); err != nil {
			return err
		}
	}
	if err := sink.Event("", "[DONE]"); err != nil {
		return err
	}
	sink.Flush()
	return streamErr
}

func (e *encoder) send(chunk map[string]any) error {
	b, err := json.Marshal(chunk)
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

func (e *encoder) openStep() error {
	if e.step {
		return nil
	}
	e.step = true
	return e.send(map[string]any{"type": "start-step"})
}

func (e *encoder) closeParts() error {
	if e.textID != "" {
		if err := e.send(map[string]any{"type": "text-end", "id": e.textID}); err != nil {
			return err
		}
		e.textID = ""
	}
	if e.thinkID != "" {
		if err := e.send(map[string]any{"type": "reasoning-end", "id": e.thinkID}); err != nil {
			return err
		}
		e.thinkID = ""
	}
	return nil
}

func rawOrNull(b json.RawMessage) json.RawMessage {
	if len(b) == 0 || !json.Valid(b) {
		return json.RawMessage("null")
	}
	return b
}

func (e *encoder) event(ev ai.Event) error {
	switch x := ev.(type) {
	case ai.TextDelta:
		if err := e.openStep(); err != nil {
			return err
		}
		if e.thinkID != "" {
			if err := e.closeParts(); err != nil {
				return err
			}
		}
		if e.textID == "" {
			e.textID = e.nextID("text")
			if err := e.send(map[string]any{"type": "text-start", "id": e.textID}); err != nil {
				return err
			}
		}
		return e.send(map[string]any{"type": "text-delta", "id": e.textID, "delta": x.Text})
	case ai.ReasoningDelta:
		if err := e.openStep(); err != nil {
			return err
		}
		if e.textID != "" {
			if err := e.closeParts(); err != nil {
				return err
			}
		}
		if e.thinkID == "" {
			e.thinkID = e.nextID("reasoning")
			if err := e.send(map[string]any{"type": "reasoning-start", "id": e.thinkID}); err != nil {
				return err
			}
		}
		return e.send(map[string]any{"type": "reasoning-delta", "id": e.thinkID, "delta": x.Text})
	case ai.ToolCallStart:
		if err := e.openStep(); err != nil {
			return err
		}
		if err := e.closeParts(); err != nil {
			return err
		}
		e.names[x.ID] = x.Name
		return e.send(map[string]any{"type": "tool-input-start", "toolCallId": x.ID, "toolName": x.Name})
	case ai.ToolCallDelta:
		return e.send(map[string]any{"type": "tool-input-delta", "toolCallId": x.ID, "inputTextDelta": x.Args})
	case ai.ToolCallEnd:
		if err := e.openStep(); err != nil {
			return err
		}
		if err := e.closeParts(); err != nil {
			return err
		}
		chunk := map[string]any{"type": "tool-input-available", "toolCallId": x.Call.ID, "toolName": x.Call.Name, "input": rawOrNull(x.Call.Args)}
		if x.Call.Hosted {
			chunk["providerExecuted"] = true
		}
		return e.send(chunk)
	case ai.ToolResult:
		if x.IsError {
			return e.send(map[string]any{"type": "tool-output-error", "toolCallId": x.CallID, "errorText": string(x.Output)})
		}
		return e.send(map[string]any{"type": "tool-output-available", "toolCallId": x.CallID, "output": rawOrNull(x.Output)})
	case ai.StepFinish:
		if err := e.openStep(); err != nil {
			return err
		}
		if err := e.closeParts(); err != nil {
			return err
		}
		e.step = false
		return e.send(map[string]any{"type": "finish-step"})
	case ai.ApprovalRequested:
		return e.send(map[string]any{"type": "data-approval", "id": x.Request.ID, "data": map[string]any{
			"toolCallId": x.Request.ID, "toolName": x.Request.Tool, "input": rawOrNull(x.Request.Args)}})
	case ai.FailoverEvent:
		data := map[string]any{"from": x.From, "to": x.To}
		if x.Err != nil {
			data["error"] = x.Err.Error()
		}
		return e.send(map[string]any{"type": "data-failover", "data": data, "transient": true})
	case ai.Finish:
		if err := e.closeParts(); err != nil {
			return err
		}
		chunk := map[string]any{"type": "finish"}
		if x.Response != nil {
			chunk["messageMetadata"] = map[string]any{
				"finishReason": x.Response.FinishReason,
				"usage":        map[string]int{"inputTokens": x.Response.Usage.Input, "outputTokens": x.Response.Usage.Output},
			}
		}
		return e.send(chunk)
	}
	return nil
}
