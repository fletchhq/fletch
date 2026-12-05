package openai_test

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
	"github.com/fletchhq/fletch/ai/openai"
)

var ctx = context.Background()

func key(env string) string {
	if aitest.Recording() {
		return os.Getenv(env)
	}
	return "test-key"
}

func TestResponsesContract(t *testing.T) {
	model := cmp.Or(os.Getenv("OPENAI_MODEL"), "gpt-5.4-mini")
	aitest.ModelContract(t, func(t *testing.T, scenario string) ai.Model {
		t.Helper()
		c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", "responses", scenario+".json"))
		id := model
		if scenario == aitest.ScenarioInvalidRequest {
			// max_output_tokens below the minimum is a reliable 400.
			return badMaxTokens{openai.New(key("OPENAI_API_KEY"), openai.WithHTTPClient(c.Client())).Model(id)}
		}
		return openai.New(key("OPENAI_API_KEY"), openai.WithHTTPClient(c.Client())).Model(id)
	})
}

func TestChatContract(t *testing.T) {
	base := cmp.Or(os.Getenv("OPENAI_COMPAT_BASE_URL"), openai.DefaultBaseURL)
	model := cmp.Or(os.Getenv("OPENAI_COMPAT_MODEL"), "llama3.2")
	aitest.ModelContract(t, func(t *testing.T, scenario string) ai.Model {
		t.Helper()
		c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", "chat", scenario+".json"))
		id := model
		if scenario == aitest.ScenarioInvalidRequest {
			id = "nope"
		}
		return openai.Compatible(base, key("OPENAI_COMPAT_API_KEY"), openai.WithHTTPClient(c.Client()), openai.WithName("ollama")).Model(id)
	})
}

// badMaxTokens sends a max_output_tokens the API rejects.
type badMaxTokens struct{ *openai.Model }

func (b badMaxTokens) Generate(ctx context.Context, req *ai.Request) (*ai.Response, error) {
	r := req.Clone()
	r.MaxTokens = 1
	return b.Model.Generate(ctx, r)
}

func TestResponsesWireFormat(t *testing.T) {
	c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", "responses", "tools.json"))
	m := openai.New("k", openai.WithHTTPClient(c.Client())).Model("gpt-5.4-mini")
	_, err := ai.GenerateText(ctx, m, ai.User(aitest.PromptTools), ai.WithTools(aitest.WeatherTool()), ai.WithMaxSteps(3),
		ai.WithSystem("Be brief."), ai.WithProviderOptions("openai", map[string]any{"store": false}), ai.WithToolChoice(ai.ToolRequired))
	if err != nil {
		t.Fatal(err)
	}
	reqs := c.Requests()
	var first, second map[string]any
	_ = json.Unmarshal(reqs[0], &first)
	_ = json.Unmarshal(reqs[1], &second)
	if first["instructions"] != "Be brief." || first["store"] != false || first["tool_choice"] != "required" {
		t.Errorf("first request = %s", reqs[0])
	}
	tool := first["tools"].([]any)[0].(map[string]any)
	if tool["type"] != "function" || tool["name"] != "get_weather" || tool["parameters"] == nil {
		t.Errorf("tool = %v", tool)
	}
	input := second["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("second input = %v", input)
	}
	call, out := input[1].(map[string]any), input[2].(map[string]any)
	if call["type"] != "function_call" || call["call_id"] != "call_w1" || call["arguments"] != `{"city":"Paris"}` {
		t.Errorf("call item = %v", call)
	}
	if out["type"] != "function_call_output" || out["call_id"] != "call_w1" || !strings.Contains(out["output"].(string), "sunny") {
		t.Errorf("output item = %v", out)
	}
}

func TestStructuredOutputUsesStrictSchema(t *testing.T) {
	c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", "responses", "object.json"))
	m := openai.New("k", openai.WithHTTPClient(c.Client())).Model("gpt-5.4-mini")
	if _, _, err := ai.GenerateObject[aitest.ContractCity](ctx, m, ai.User(aitest.PromptObject)); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Text struct {
			Format struct {
				Type   string          `json:"type"`
				Name   string          `json:"name"`
				Strict bool            `json:"strict"`
				Schema json.RawMessage `json:"schema"`
			} `json:"format"`
		} `json:"text"`
	}
	_ = json.Unmarshal(c.Requests()[0], &body)
	f := body.Text.Format
	if f.Type != "json_schema" || f.Name != "ContractCity" || !f.Strict || strings.Contains(string(f.Schema), `"format"`) || !strings.Contains(string(f.Schema), `"additionalProperties":false`) {
		t.Errorf("format = %+v %s", f, f.Schema)
	}
}

// capture is a test server that records request bodies and paths and
// answers with fixed bodies in turn.
type capture struct {
	srv     *httptest.Server
	bodies  []string
	paths   []string
	headers []http.Header
}

func newCapture(t *testing.T, ctype string, replies ...string) *capture {
	t.Helper()
	c := &capture{}
	n := 0
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.bodies = append(c.bodies, string(b))
		c.paths = append(c.paths, r.URL.RequestURI())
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

const okResponse = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`

type deferredTool struct{ ai.Tool }

func (deferredTool) Deferred() bool { return true }

func TestHostedAndDeferredTools(t *testing.T) {
	c := newCapture(t, "application/json", okResponse)
	m := openai.New("k", openai.WithBaseURL(c.srv.URL)).Model("gpt-5.4")
	req := &ai.Request{Messages: []ai.Message{ai.User("hi")}, Tools: []ai.Tool{openai.WebSearch(), openai.FileSearch("vs_1"), deferredTool{aitest.WeatherTool()}}, DeferTools: true}
	if _, err := m.Generate(ctx, req); err != nil {
		t.Fatal(err)
	}
	var body struct{ Tools []map[string]any }
	_ = json.Unmarshal([]byte(c.bodies[0]), &body)
	types := []string{}
	for _, tl := range body.Tools {
		types = append(types, tl["type"].(string))
	}
	if strings.Join(types, ",") != "web_search,file_search,function,tool_search" || body.Tools[2]["defer_loading"] != true {
		t.Errorf("tools = %v", body.Tools)
	}
	if !m.NativeToolSearch() {
		t.Error("Responses model has no native tool search")
	}
	compat := openai.Compatible(c.srv.URL, "").Model("x")
	if _, err := compat.Generate(ctx, &ai.Request{Messages: []ai.Message{ai.User("hi")}, Tools: []ai.Tool{openai.WebSearch()}}); !errors.Is(err, ai.ErrInvalidRequest) {
		t.Errorf("hosted tool on a compatible model: %v", err)
	}
	if compat.NativeToolSearch() {
		t.Error("chat model claims native tool search")
	}
}

func TestAzure(t *testing.T) {
	c := newCapture(t, "application/json", okResponse)
	m := openai.Azure(c.srv.URL, "my-deploy", "azure-key")
	res, err := ai.GenerateText(ctx, m, ai.User("hi"))
	if err != nil || res.Text() != "ok" {
		t.Fatalf("res %v err %v", res, err)
	}
	if c.paths[0] != "/openai/v1/responses" || c.headers[0].Get("api-key") != "azure-key" || c.headers[0].Get("Authorization") != "" || !strings.Contains(c.bodies[0], `"model":"my-deploy"`) {
		t.Errorf("path %s headers %v body %s", c.paths[0], c.headers[0], c.bodies[0])
	}
	if m.Provider() != "azure" {
		t.Errorf("provider = %s", m.Provider())
	}
}

func TestResponsesStreamToolCall(t *testing.T) {
	stream := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"id\":\"fc_9\",\"call_id\":\"call_9\",\"name\":\"get_weather\",\"arguments\":\"\"}}\n\n" +
		"data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_9\",\"delta\":\"{\\\"city\\\":\"}\n\n" +
		"data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_9\",\"delta\":\"\\\"Oslo\\\"}\"}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"id\":\"fc_9\",\"call_id\":\"call_9\",\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"Oslo\\\"}\"}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"function_call\",\"call_id\":\"call_9\",\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"Oslo\\\"}\"}],\"usage\":{\"input_tokens\":5,\"output_tokens\":7}}}\n\n"
	c := newCapture(t, "text/event-stream", stream)
	m := openai.New("k", openai.WithBaseURL(c.srv.URL)).Model("gpt-5.4")
	var kinds []string
	var res *ai.Response
	for e, err := range m.Stream(ctx, &ai.Request{Messages: []ai.Message{ai.User("weather")}}) {
		if err != nil {
			t.Fatal(err)
		}
		switch x := e.(type) {
		case ai.ToolCallStart:
			kinds = append(kinds, "start:"+x.ID)
		case ai.ToolCallDelta:
			kinds = append(kinds, "delta:"+x.ID)
		case ai.ToolCallEnd:
			kinds = append(kinds, "end:"+string(x.Call.Args))
		case ai.Finish:
			res = x.Response
		}
	}
	if strings.Join(kinds, " ") != `start:call_9 delta:call_9 delta:call_9 end:{"city":"Oslo"}` || res.FinishReason != ai.FinishToolCalls {
		t.Errorf("events %v, finish %v", kinds, res)
	}
}

func TestChatStreamToolCallAndMidStreamError(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"city\\\":\\\"Rome\\\"}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n"
	c := newCapture(t, "text/event-stream", stream, "data: {\"error\":{\"message\":\"server overloaded\",\"type\":\"server_error\"}}\n\n")
	m := openai.Compatible(c.srv.URL, "").Model("x")
	res, err := ai.Collect(m.Stream(ctx, &ai.Request{Messages: []ai.Message{ai.User("hi")}}))
	if err != nil {
		t.Fatal(err)
	}
	calls := res.ToolCalls()
	if len(calls) != 1 || string(calls[0].Args) != `{"city":"Rome"}` || res.FinishReason != ai.FinishToolCalls || res.Usage.Output != 4 {
		t.Errorf("res = %+v", res)
	}
	if !strings.Contains(c.bodies[0], `"stream_options":{"include_usage":true}`) {
		t.Errorf("body = %s", c.bodies[0])
	}
	_, err = ai.Collect(m.Stream(ctx, &ai.Request{Messages: []ai.Message{ai.User("hi")}}))
	if !errors.Is(err, ai.ErrOverloaded) {
		t.Errorf("mid-stream error = %v, want ErrOverloaded", err)
	}
}

func TestErrorMapping(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{429, `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","code":"insufficient_quota"}}`, ai.ErrInsufficientCredits},
		{400, `{"error":{"message":"This model's maximum context length is 128000 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`, ai.ErrContextLength},
		{503, `{"error":{"message":"The engine is currently overloaded","type":"server_error"}}`, ai.ErrOverloaded},
		{401, `{"error":{"message":"Incorrect API key","type":"invalid_request_error","code":"invalid_api_key"}}`, ai.ErrInvalidRequest},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		_, err := openai.New("k", openai.WithBaseURL(srv.URL)).Model("m").Generate(ctx, &ai.Request{Messages: []ai.Message{ai.User("x")}})
		srv.Close()
		if !errors.Is(err, c.want) {
			t.Errorf("%d %s: err = %v, want %v", c.status, c.body, err, c.want)
		}
	}
}

func TestMedia(t *testing.T) {
	c := newCapture(t, "application/json",
		`{"data":[{"index":1,"embedding":[0.5,0.25]},{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":4}}`,
		`{"data":[{"b64_json":"aGk=","revised_prompt":"a cat"}],"output_format":"webp"}`,
		`ID3audio`,
		`{"text":"hello there"}`,
	)
	cl := openai.New("k", openai.WithBaseURL(c.srv.URL))
	var (
		_ ai.Embedder        = cl.EmbeddingModel("e")
		_ ai.ImageGenerator  = cl.ImageModel("i")
		_ ai.SpeechGenerator = cl.SpeechModel("s")
		_ ai.Transcriber     = cl.TranscriptionModel("t")
	)
	emb, err := cl.EmbeddingModel("text-embedding-3-small").Embed(ctx, []string{"a", "b"}, ai.WithDimensions(2))
	if err != nil || emb.Vectors[0][0] != 1 || emb.Vectors[1][1] != 0.25 || emb.Usage.Input != 4 || !strings.Contains(c.bodies[0], `"dimensions":2`) {
		t.Errorf("embed = %+v, %v, body %s", emb, err, c.bodies[0])
	}
	img, err := cl.ImageModel("gpt-image-1").GenerateImage(ctx, ai.ImagePrompt{Prompt: "a cat", Size: "1024x1024"})
	if err != nil || string(img.Data) != "hi" || img.MIMEType != "image/webp" || img.RevisedPrompt != "a cat" {
		t.Errorf("image = %+v, %v", img, err)
	}
	rc, err := cl.SpeechModel("gpt-4o-mini-tts").Speak(ctx, "hello", ai.WithVoice("verse"))
	if err != nil {
		t.Fatal(err)
	}
	audio, _ := io.ReadAll(rc)
	rc.Close()
	if string(audio) != "ID3audio" || !strings.Contains(c.bodies[2], `"voice":"verse"`) || c.paths[2] != "/audio/speech" {
		t.Errorf("speech %q body %s", audio, c.bodies[2])
	}
	tr, err := cl.TranscriptionModel("gpt-4o-transcribe").Transcribe(ctx, strings.NewReader("RIFF"), ai.WithFilename("a.wav"), ai.WithLanguage("en"))
	if err != nil || tr.Text != "hello there" || tr.Language != "en" {
		t.Errorf("transcript = %+v, %v", tr, err)
	}
	if !strings.Contains(c.headers[3].Get("Content-Type"), "multipart/form-data") || !strings.Contains(c.bodies[3], `filename="a.wav"`) || !strings.Contains(c.bodies[3], "gpt-4o-transcribe") {
		t.Errorf("transcription upload: %v %s", c.headers[3], c.bodies[3])
	}
}
