package gemini_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/gemini"
)

var ctx = context.Background()

func client(t *testing.T, c *aitest.Cassette) *gemini.Client {
	t.Helper()
	k := "test-key"
	if aitest.Recording() {
		k = os.Getenv("GEMINI_API_KEY")
	}
	return gemini.New(k, gemini.WithHTTPClient(c.Client()))
}

func TestContract(t *testing.T) {
	model := cmp.Or(os.Getenv("GEMINI_MODEL"), "gemini-2.5-flash")
	aitest.ModelContract(t, func(t *testing.T, scenario string) ai.Model {
		t.Helper()
		c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", scenario+".json"))
		id := model
		if scenario == aitest.ScenarioInvalidRequest {
			id = "gemini-nope"
		}
		return client(t, c).Model(id)
	})
}

func TestWireFormatAndThoughtSignature(t *testing.T) {
	c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", "tools.json"))
	m := client(t, c).Model("gemini-2.5-flash")
	res, err := ai.GenerateText(ctx, m, ai.User(aitest.PromptTools), ai.WithTools(aitest.WeatherTool()), ai.WithMaxSteps(3), ai.WithSystem("Be brief."))
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps[0].Message.ToolCalls()[0].Signature != "CiQBVKhc7sig" {
		t.Errorf("call = %+v", res.Steps[0].Message.ToolCalls())
	}
	var first, second map[string]any
	_ = json.Unmarshal(c.Requests()[0], &first)
	_ = json.Unmarshal(c.Requests()[1], &second)
	if first["systemInstruction"] == nil {
		t.Errorf("first request = %s", c.Requests()[0])
	}
	decl := first["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)
	params := decl["parameters"].(map[string]any)
	if params["type"] != "OBJECT" || params["additionalProperties"] != nil {
		t.Errorf("parameters = %v", params)
	}
	contents := second["contents"].([]any)
	model := contents[1].(map[string]any)
	call := model["parts"].([]any)[0].(map[string]any)
	if model["role"] != "model" || call["thoughtSignature"] != "CiQBVKhc7sig" || call["functionCall"].(map[string]any)["id"] != nil {
		t.Errorf("model turn = %v", model)
	}
	resp := contents[2].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)
	if resp["name"] != "get_weather" || resp["response"].(map[string]any)["conditions"] != "sunny" {
		t.Errorf("function response = %v", resp)
	}
	if res.Steps[0].Usage.Reasoning != 40 || res.Steps[0].Usage.Output != 45 {
		t.Errorf("usage = %+v, want thoughts counted in output", res.Steps[0].Usage)
	}
}

func TestResponseSchemaAndRetryDelay(t *testing.T) {
	c := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", "object.json"))
	if _, _, err := ai.GenerateObject[aitest.ContractCity](ctx, client(t, c).Model("gemini-2.5-flash"), ai.User(aitest.PromptObject)); err != nil {
		t.Fatal(err)
	}
	var body struct {
		GenerationConfig struct {
			ResponseMimeType string         `json:"responseMimeType"`
			ResponseSchema   map[string]any `json:"responseSchema"`
		} `json:"generationConfig"`
	}
	_ = json.Unmarshal(c.Requests()[0], &body)
	gc := body.GenerationConfig
	if gc.ResponseMimeType != "application/json" || gc.ResponseSchema["type"] != "OBJECT" {
		t.Errorf("generationConfig = %+v", gc)
	}

	c = aitest.NewCassette(t, filepath.Join("testdata", "cassettes", "rate_limited.json"))
	_, err := ai.GenerateText(ctx, client(t, c).Model("gemini-2.5-flash"), ai.User(aitest.PromptText), ai.WithMaxTokens(64))
	var pe *ai.ProviderError
	if !errors.As(err, &pe) || pe.RetryAfter != 17*time.Second {
		t.Errorf("err = %#v, want RetryAfter 17s from RetryInfo", err)
	}
}

func TestHostedSearchAndEmbeddings(t *testing.T) {
	var bodies, paths []string
	replies := []string{
		`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`,
		`{"embeddings":[{"values":[0.1,0.2]},{"values":[0.3,0.4]}]}`,
		`{"promptFeedback":{"blockReason":"SAFETY"}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		paths = append(paths, r.URL.Path+"|"+r.Header.Get("x-goog-api-key"))
		_, _ = io.WriteString(w, replies[len(bodies)-1])
	}))
	defer srv.Close()
	c := gemini.New("gk", gemini.WithBaseURL(srv.URL))
	res, err := ai.GenerateText(ctx, c.Model("gemini-2.5-flash"), ai.User("news?"), ai.WithTools(gemini.GoogleSearch()))
	if err != nil || res.Text() != "ok" || !strings.Contains(bodies[0], `"googleSearch":{}`) || paths[0] != "/models/gemini-2.5-flash:generateContent|gk" {
		t.Errorf("search: %v %v %s %s", res, err, bodies[0], paths[0])
	}
	var _ ai.Embedder = c.EmbeddingModel("e")
	emb, err := c.EmbeddingModel("gemini-embedding-001").Embed(ctx, []string{"a", "b"}, ai.WithEmbedTask("RETRIEVAL_QUERY"), ai.WithDimensions(2))
	if err != nil || len(emb.Vectors) != 2 || emb.Vectors[1][0] != 0.3 || !strings.Contains(bodies[1], `"taskType":"RETRIEVAL_QUERY"`) || !strings.Contains(paths[1], ":batchEmbedContents") {
		t.Errorf("embed: %+v %v %s", emb, err, bodies[1])
	}
	_, err = c.Model("gemini-2.5-flash").Generate(ctx, &ai.Request{Messages: []ai.Message{ai.User("x")}})
	if !errors.Is(err, ai.ErrContentFiltered) {
		t.Errorf("blocked prompt: %v", err)
	}
}

func TestStreamFunctionCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("alt") != "sse" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"plan\",\"thought\":true}]}}]}\n\n"+
			"data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"get_weather\",\"args\":{\"city\":\"Kyiv\"}}}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":4,\"candidatesTokenCount\":6}}\n\n")
	}))
	defer srv.Close()
	m := gemini.New("k", gemini.WithBaseURL(srv.URL)).Model("gemini-2.5-flash")
	var kinds []string
	var res *ai.Response
	for e, err := range m.Stream(ctx, &ai.Request{Messages: []ai.Message{ai.User("x")}}) {
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, strings.TrimPrefix(fmt.Sprintf("%T", e), "ai."))
		if f, ok := e.(ai.Finish); ok {
			res = f.Response
		}
	}
	if strings.Join(kinds, " ") != "ReasoningDelta ToolCallStart ToolCallDelta ToolCallEnd Finish" || res.FinishReason != ai.FinishToolCalls || res.ToolCalls()[0].ID == "" {
		t.Errorf("events %v res %+v", kinds, res)
	}
}

func sseServer(body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
}

const overloadedEvent = "data: {\"error\":{\"code\":503,\"message\":\"The model is overloaded\",\"status\":\"UNAVAILABLE\"}}\n\n"

func TestStreamInlineErrorBeforeContentFailsOver(t *testing.T) {
	srv := sseServer(overloadedEvent)
	defer srv.Close()
	primary := gemini.New("k", gemini.WithBaseURL(srv.URL)).Model("gemini-2.5-pro")
	for _, err := range primary.Stream(ctx, &ai.Request{Messages: []ai.Message{ai.User("x")}}) {
		if !errors.Is(err, ai.ErrOverloaded) {
			t.Fatalf("err = %v, want ErrOverloaded", err)
		}
		break
	}
	fb := aitest.NewModel(aitest.Text("from fallback"))
	var text string
	for e, err := range ai.Failover(primary, fb).Stream(ctx, &ai.Request{Messages: []ai.Message{ai.User("x")}}) {
		if err != nil {
			t.Fatal(err)
		}
		if f, ok := e.(ai.Finish); ok {
			text = f.Response.Text()
		}
	}
	if text != "from fallback" {
		t.Errorf("text = %q, want fallback answer", text)
	}
}

func TestStreamInlineErrorMidStreamIsYielded(t *testing.T) {
	srv := sseServer("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"par\"}]}}]}\n\n" +
		"data: {\"error\":{\"code\":429,\"message\":\"quota\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n")
	defer srv.Close()
	m := gemini.New("k", gemini.WithBaseURL(srv.URL)).Model("gemini-2.5-flash")
	var sawText, sawFinish bool
	var got error
	for e, err := range m.Stream(ctx, &ai.Request{Messages: []ai.Message{ai.User("x")}}) {
		if err != nil {
			got = err
			break
		}
		switch e.(type) {
		case ai.TextDelta:
			sawText = true
		case ai.Finish:
			sawFinish = true
		}
	}
	if !sawText || sawFinish || !errors.Is(got, ai.ErrRateLimited) {
		t.Errorf("text %v finish %v err %v", sawText, sawFinish, got)
	}
}
