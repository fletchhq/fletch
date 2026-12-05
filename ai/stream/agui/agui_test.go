package agui_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/stream/agui"
)

type sink struct{ lines []string }

func (s *sink) Event(name, data string) error {
	s.lines = append(s.lines, name+"|"+data)
	return nil
}
func (s *sink) Flush() {}

func TestEncodeToolRun(t *testing.T) {
	tool := ai.NewTool("lookup", "", func(_ context.Context, in struct {
		Q string `json:"q"`
	}) (string, error) {
		return "found " + in.Q, nil
	})
	m := aitest.NewModel(aitest.Text("One sec."), aitest.CallTool("lookup", `{"q":"x"}`), aitest.Text("Done."))
	s := &sink{}
	err := agui.Encode(s, ai.StreamText(context.Background(), m, ai.User("hi"), ai.WithTools(tool), ai.WithMaxSteps(2)), agui.WithThreadID("th_1"), agui.WithRunID("run_1"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`|{"runId":"run_1","threadId":"th_1","type":"RUN_STARTED"}`,
		`|{"stepName":"step_0","type":"STEP_STARTED"}`,
		`|{"messageId":"msg_1","role":"assistant","type":"TEXT_MESSAGE_START"}`,
		`|{"delta":"One ","messageId":"msg_1","type":"TEXT_MESSAGE_CONTENT"}`,
		`|{"delta":"sec.","messageId":"msg_1","type":"TEXT_MESSAGE_CONTENT"}`,
		`|{"messageId":"msg_1","type":"TEXT_MESSAGE_END"}`,
		`|{"toolCallId":"call_1","toolCallName":"lookup","type":"TOOL_CALL_START"}`,
		`|{"delta":"{\"q\":\"x\"}","toolCallId":"call_1","type":"TOOL_CALL_ARGS"}`,
		`|{"toolCallId":"call_1","type":"TOOL_CALL_END"}`,
		`|{"content":"\"found x\"","messageId":"result_call_1","role":"tool","toolCallId":"call_1","type":"TOOL_CALL_RESULT"}`,
		`|{"stepName":"step_0","type":"STEP_FINISHED"}`,
		`|{"stepName":"step_1","type":"STEP_STARTED"}`,
		`|{"messageId":"msg_2","role":"assistant","type":"TEXT_MESSAGE_START"}`,
		`|{"delta":"Done.","messageId":"msg_2","type":"TEXT_MESSAGE_CONTENT"}`,
		`|{"messageId":"msg_2","type":"TEXT_MESSAGE_END"}`,
		`|{"stepName":"step_1","type":"STEP_FINISHED"}`,
		`|{"outcome":{"type":"success"},"result":{"finishReason":"stop","usage":{"inputTokens":20,"outputTokens":10}},"runId":"run_1","threadId":"th_1","type":"RUN_FINISHED"}`,
	}
	if got := strings.Join(s.lines, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("events:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

func TestEncodeApprovalInterrupt(t *testing.T) {
	tool := ai.NewTool("pay", "", func(context.Context, struct{}) (string, error) { return "", nil }, ai.RequireApproval())
	s := &sink{}
	if err := agui.Encode(s, ai.StreamText(context.Background(), aitest.NewModel(aitest.CallTool("pay", `{}`)), ai.User("pay"), ai.WithTools(tool))); err != nil {
		t.Fatal(err)
	}
	last := s.lines[len(s.lines)-1]
	for _, want := range []string{
		`"type":"RUN_FINISHED"`,
		`"outcome":{"interrupts":[{"id":"call_1","message":"Approve the call to pay?","metadata":{"ag-ui:tool-execution":"server","args":{},"toolName":"pay"},"reason":"tool_call","responseSchema":{`,
		`"toolCallId":"call_1"}],"type":"interrupt"}`,
	} {
		if !strings.Contains(last, want) {
			t.Errorf("last event lacks %s:\n%s", want, last)
		}
	}
}

func TestEncodeError(t *testing.T) {
	s := &sink{}
	err := agui.Encode(s, ai.StreamText(context.Background(), aitest.Fail(ai.ErrOverloaded), ai.User("hi")))
	if !errors.Is(err, ai.ErrOverloaded) {
		t.Fatalf("err = %v", err)
	}
	if last := s.lines[len(s.lines)-1]; !strings.Contains(last, `"type":"RUN_ERROR"`) || !strings.Contains(last, "overloaded") {
		t.Errorf("last event = %s", last)
	}
}

func TestNewSink(t *testing.T) {
	w := httptest.NewRecorder()
	s := agui.NewSink(w)
	_ = s.Event("", `{"type":"RUN_STARTED"}`)
	s.Flush()
	if w.Header().Get("Content-Type") != "text/event-stream" || w.Body.String() != "data: {\"type\":\"RUN_STARTED\"}\n\n" || !w.Flushed {
		t.Errorf("headers %v body %q", w.Header(), w.Body.String())
	}
}
