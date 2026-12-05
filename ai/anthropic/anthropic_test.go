package anthropic_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/anthropic"
)

var ctx = context.Background()

func TestContract(t *testing.T) {
	k := "test-key"
	if aitest.Recording() {
		k = os.Getenv("ANTHROPIC_API_KEY")
	}
	model := cmp.Or(os.Getenv("ANTHROPIC_MODEL"), "claude-haiku-5-5")
	aitest.ModelContract(t, func(t *testing.T, scenario string) ai.Model {
		t.Helper()
		c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", scenario+".json"))
		id := model
		if scenario == aitest.ScenarioInvalidRequest {
			id = "claude-nope"
		}
		return anthropic.New(k, anthropic.WithHTTPClient(c.Client())).Model(id)
	})
}

func TestWireFormat(t *testing.T) {
	c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", "tools.json"))
	m := anthropic.New("k", anthropic.WithHTTPClient(c.Client())).Model("claude-haiku-5-5")
	_, err := ai.GenerateText(ctx, m, ai.User(aitest.PromptTools), ai.WithTools(aitest.WeatherTool()), ai.WithMaxSteps(3),
		ai.WithSystem("Be brief."), ai.WithCache(ai.CacheSystem|ai.CacheTools|ai.CacheHistory))
	if err != nil {
		t.Fatal(err)
	}
	var second struct {
		System   []map[string]any `json:"system"`
		Tools    []map[string]any `json:"tools"`
		Messages []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
		MaxTokens int `json:"max_tokens"`
	}
	if err := json.Unmarshal(c.Requests()[1], &second); err != nil {
		t.Fatal(err)
	}
	if second.System[0]["text"] != "Be brief." || second.System[0]["cache_control"] == nil || second.Tools[0]["cache_control"] == nil || second.MaxTokens != anthropic.DefaultMaxTokens {
		t.Errorf("system %v tools %v max %d", second.System, second.Tools, second.MaxTokens)
	}
	roles := []string{}
	for _, m := range second.Messages {
		roles = append(roles, m.Role)
	}
	if strings.Join(roles, ",") != "user,assistant,user" {
		t.Fatalf("roles = %v", roles)
	}
	use := second.Messages[1].Content[1]
	if use["type"] != "tool_use" || use["id"] != "toolu_01A" {
		t.Errorf("tool_use block = %v", use)
	}
	result := second.Messages[2].Content[0]
	if result["type"] != "tool_result" || result["tool_use_id"] != "toolu_01A" || result["cache_control"] == nil {
		t.Errorf("tool_result block = %v", result)
	}
}

type capture struct {
	srv     *httptest.Server
	bodies  []string
	headers []http.Header
}

func newCapture(t *testing.T, ctype string, replies ...string) *capture {
	t.Helper()
	c := &capture{}
	n := 0
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.bodies = append(c.bodies, string(b))
		c.headers = append(c.headers, r.Header.Clone())
		w.Header().Set("Content-Type", ctype)
		if n < len(replies) {
			_, _ = io.WriteString(w, replies[n])
		}
		n++
	}))
	t.Cleanup(c.srv.Close)
	return c
}

const okMessage = `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`

type deferredTool struct{ ai.Tool }

func (deferredTool) Deferred() bool { return true }

func TestHostedThinkingAndDeferredTools(t *testing.T) {
	c := newCapture(t, "application/json", okMessage)
	m := anthropic.New("sk-ant", anthropic.WithBaseURL(c.srv.URL)).Model("claude-sonnet-5-5")
	temp := 0.2
	req := &ai.Request{
		Messages:    []ai.Message{ai.User("hi")},
		Tools:       []ai.Tool{anthropic.WebSearch(3), anthropic.WebFetch(), anthropic.CodeExecution(), deferredTool{aitest.WeatherTool()}},
		DeferTools:  true,
		Reasoning:   &ai.ReasoningOptions{BudgetTokens: 2000},
		MaxTokens:   1000,
		Temperature: &temp,
	}
	if _, err := m.Generate(ctx, req); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte(c.bodies[0]), &body)
	var types []string
	for _, tl := range body["tools"].([]any) {
		d := tl.(map[string]any)
		types = append(types, cmp.Or(d["type"], any("function")).(string))
	}
	if strings.Join(types, ",") != "web_search_20250305,web_fetch_20250910,code_execution_20250825,function,tool_search_tool_bm25_20251119" {
		t.Errorf("tools = %v", types)
	}
	if body["thinking"].(map[string]any)["budget_tokens"] != 2000.0 || body["max_tokens"] != 3000.0 || body["temperature"] != nil {
		t.Errorf("thinking %v max %v temperature %v", body["thinking"], body["max_tokens"], body["temperature"])
	}
	h := c.headers[0]
	if h.Get("x-api-key") != "sk-ant" || h.Get("anthropic-version") != anthropic.Version || h.Get("anthropic-beta") != "web-fetch-2025-09-10,code-execution-2025-08-25" {
		t.Errorf("headers = %v", h)
	}
	if _, err := ai.GenerateText(ctx, m, ai.User("x"), ai.WithTools(otherHosted{})); !errors.Is(err, ai.ErrInvalidRequest) {
		t.Errorf("foreign hosted tool: %v", err)
	}
}

type otherHosted struct{ ai.Tool }

func (otherHosted) Name() string     { return "web_search" }
func (otherHosted) HostedBy() string { return "openai" }

// The thinking signature and hosted results must go back verbatim on the
// next turn, or the API rejects the request.
func TestRoundTripsThinkingAndHostedBlocks(t *testing.T) {
	first := `{"content":[` +
		`{"type":"thinking","thinking":"Let me search.","signature":"sig-abc"},` +
		`{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"fletch go"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://example.com","title":"Fletch"}]},` +
		`{"type":"text","text":"Found it."},` +
		`{"type":"tool_use","id":"toolu_9","name":"get_weather","input":{"city":"Oslo"}}` +
		`],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":100}}`
	c := newCapture(t, "application/json", first, okMessage)
	m := anthropic.New("k", anthropic.WithBaseURL(c.srv.URL)).Model("claude-sonnet-5-5")
	res, err := ai.GenerateText(ctx, m, ai.User("weather?"), ai.WithTools(aitest.WeatherTool(), anthropic.WebSearch()), ai.WithMaxSteps(2))
	if err != nil {
		t.Fatal(err)
	}
	s0 := res.Steps[0]
	if s0.FinishReason != ai.FinishToolCalls || len(s0.ToolResults) != 1 || s0.ToolResults[0].CallID != "toolu_9" {
		t.Fatalf("step 0 = %+v", s0)
	}
	if s0.Usage.Input != 110 || s0.Usage.CacheRead != 100 {
		t.Errorf("usage = %+v, want cache reads counted in input", s0.Usage)
	}
	var second struct {
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal([]byte(c.bodies[1]), &second)
	types := []string{}
	for _, b := range second.Messages[1].Content {
		types = append(types, b["type"].(string))
	}
	if strings.Join(types, ",") != "thinking,server_tool_use,web_search_tool_result,text,tool_use" {
		t.Errorf("assistant blocks sent back = %v", types)
	}
	if second.Messages[1].Content[0]["signature"] != "sig-abc" {
		t.Errorf("thinking block = %v", second.Messages[1].Content[0])
	}
}

func TestStreamToolUseAndThinking(t *testing.T) {
	ev := func(typ, data string) string { return "event: " + typ + "\ndata: " + data + "\n\n" }
	stream := ev("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":20,"output_tokens":1}}}`) +
		ev("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`) +
		ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Hmm."}}`) +
		ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"s1"}}`) +
		ev("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		ev("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_2","name":"get_weather","input":{}}}`) +
		ev("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`) +
		ev("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"Lima\"}"}}`) +
		ev("content_block_stop", `{"type":"content_block_stop","index":1}`) +
		ev("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":30}}`) +
		ev("message_stop", `{"type":"message_stop"}`)
	c := newCapture(t, "text/event-stream", stream, ev("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	m := anthropic.New("k", anthropic.WithBaseURL(c.srv.URL)).Model("claude-sonnet-5-5")
	var kinds []string
	var res *ai.Response
	for e, err := range m.Stream(ctx, &ai.Request{Messages: []ai.Message{ai.User("x")}}) {
		if err != nil {
			t.Fatal(err)
		}
		switch x := e.(type) {
		case ai.ReasoningDelta:
			kinds = append(kinds, "think")
		case ai.ToolCallStart:
			kinds = append(kinds, "start")
		case ai.ToolCallDelta:
			kinds = append(kinds, "delta")
		case ai.ToolCallEnd:
			kinds = append(kinds, "end:"+string(x.Call.Args))
		case ai.Finish:
			res = x.Response
		}
	}
	if strings.Join(kinds, " ") != `think start delta delta end:{"city":"Lima"}` {
		t.Errorf("events = %v", kinds)
	}
	r, ok := res.Message.Parts[0].(ai.Reasoning)
	if !ok || r.Signature != "s1" || res.FinishReason != ai.FinishToolCalls || res.Usage.Output != 30 || res.Usage.Input != 20 {
		t.Errorf("res = %+v", res)
	}
	_, err := ai.Collect(m.Stream(ctx, &ai.Request{Messages: []ai.Message{ai.User("x")}}))
	if !errors.Is(err, ai.ErrOverloaded) || !ai.Failoverable(err) {
		t.Errorf("stream error = %v", err)
	}
}

func TestErrorMapping(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, ai.ErrOverloaded},
		{400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`, ai.ErrContextLength},
		{400, `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`, ai.ErrInsufficientCredits},
		{500, `{"type":"error","error":{"type":"api_error","message":"Internal server error"}}`, ai.ErrOverloaded},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		_, err := anthropic.New("k", anthropic.WithBaseURL(srv.URL)).Model("m").Generate(ctx, &ai.Request{Messages: []ai.Message{ai.User("x")}})
		srv.Close()
		if !errors.Is(err, c.want) {
			t.Errorf("%d %s: err = %v, want %v", c.status, c.body, err, c.want)
		}
	}
}

func TestStructuredOutputConfig(t *testing.T) {
	c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", "object.json"))
	m := anthropic.New("k", anthropic.WithHTTPClient(c.Client())).Model("claude-haiku-5-5")
	if _, _, err := ai.GenerateObject[aitest.ContractCity](ctx, m, ai.User(aitest.PromptObject)); err != nil {
		t.Fatal(err)
	}
	body := string(c.Requests()[0])
	if !strings.Contains(body, `"output_config":{"format":{"schema":{`) || strings.Contains(body, `"minimum"`) {
		t.Errorf("body = %s", body)
	}
}
