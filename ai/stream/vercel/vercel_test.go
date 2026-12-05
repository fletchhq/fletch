package vercel_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/stream/vercel"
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
	err := vercel.Encode(s, ai.StreamText(context.Background(), m, ai.User("hi"), ai.WithTools(tool), ai.WithMaxSteps(2)), vercel.WithMessageID("msg_1"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`|{"messageId":"msg_1","type":"start"}`,
		`|{"type":"start-step"}`,
		`|{"id":"text_1","type":"text-start"}`,
		`|{"delta":"One ","id":"text_1","type":"text-delta"}`,
		`|{"delta":"sec.","id":"text_1","type":"text-delta"}`,
		`|{"id":"text_1","type":"text-end"}`,
		`|{"toolCallId":"call_1","toolName":"lookup","type":"tool-input-start"}`,
		`|{"inputTextDelta":"{\"q\":\"x\"}","toolCallId":"call_1","type":"tool-input-delta"}`,
		`|{"input":{"q":"x"},"toolCallId":"call_1","toolName":"lookup","type":"tool-input-available"}`,
		`|{"output":"found x","toolCallId":"call_1","type":"tool-output-available"}`,
		`|{"type":"finish-step"}`,
		`|{"type":"start-step"}`,
		`|{"id":"text_2","type":"text-start"}`,
		`|{"delta":"Done.","id":"text_2","type":"text-delta"}`,
		`|{"id":"text_2","type":"text-end"}`,
		`|{"type":"finish-step"}`,
		`|{"messageMetadata":{"finishReason":"stop","usage":{"inputTokens":20,"outputTokens":10}},"type":"finish"}`,
		`|[DONE]`,
	}
	if got := strings.Join(s.lines, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("chunks:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

func TestEncodeErrorAndApproval(t *testing.T) {
	s := &sink{}
	err := vercel.Encode(s, ai.StreamText(context.Background(), aitest.Fail(ai.ErrOverloaded), ai.User("hi")))
	if !errors.Is(err, ai.ErrOverloaded) {
		t.Fatalf("err = %v", err)
	}
	if n := len(s.lines); !strings.Contains(s.lines[n-2], `"type":"error"`) || s.lines[n-1] != "|[DONE]" {
		t.Errorf("tail = %v", s.lines[n-2:])
	}
	tool := ai.NewTool("pay", "", func(context.Context, struct{}) (string, error) { return "", nil }, ai.RequireApproval())
	s = &sink{}
	if err := vercel.Encode(s, ai.StreamText(context.Background(), aitest.NewModel(aitest.CallTool("pay", `{}`)), ai.User("pay"), ai.WithTools(tool))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(s.lines, "\n"), `{"data":{"input":{},"toolCallId":"call_1","toolName":"pay"},"id":"call_1","type":"data-approval"}`) {
		t.Errorf("no data-approval chunk:\n%s", strings.Join(s.lines, "\n"))
	}
}

func TestNewSink(t *testing.T) {
	w := httptest.NewRecorder()
	s := vercel.NewSink(w)
	_ = s.Event("", `{"type":"start"}`)
	s.Flush()
	if w.Header().Get("X-Vercel-Ai-Ui-Message-Stream") != "v1" || w.Body.String() != "data: {\"type\":\"start\"}\n\n" || !w.Flushed {
		t.Errorf("headers %v body %q", w.Header(), w.Body.String())
	}
}
