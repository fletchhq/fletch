package bedrock_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/bedrock"
)

const modelID = "anthropic.claude-test-v1"

// reply is one canned answer of the stub: JSON for Converse, events for
// ConverseStream, or an AWS error.
type reply struct {
	status  int
	errType string
	body    string
	events  [][2]string
}

// stub is the Bedrock runtime endpoint: it answers in order and records
// each request.
type stub struct {
	mu      sync.Mutex
	replies []reply
	paths   []string
	bodies  []map[string]any
	auth    []string
}

func (s *stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	s.mu.Lock()
	s.paths = append(s.paths, r.URL.EscapedPath())
	s.bodies = append(s.bodies, body)
	s.auth = append(s.auth, r.Header.Get("Authorization"))
	if len(s.replies) == 0 {
		s.mu.Unlock()
		http.Error(w, "no reply scripted", 500)
		return
	}
	rep := s.replies[0]
	s.replies = s.replies[1:]
	s.mu.Unlock()
	if rep.errType != "" {
		w.Header().Set("X-Amzn-Errortype", rep.errType)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.status)
		_, _ = w.Write([]byte(`{"message":` + quote(rep.body) + `}`))
		return
	}
	if rep.events != nil {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		enc := eventstream.NewEncoder()
		var buf bytes.Buffer
		for _, e := range rep.events {
			msg := eventstream.Message{Payload: []byte(e[1])}
			msg.Headers.Set(":message-type", eventstream.StringValue("event"))
			msg.Headers.Set(":event-type", eventstream.StringValue(e[0]))
			msg.Headers.Set(":content-type", eventstream.StringValue("application/json"))
			_ = enc.Encode(&buf, msg)
		}
		_, _ = w.Write(buf.Bytes())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(rep.body))
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func newModel(t *testing.T, replies ...reply) (*bedrock.Model, *stub) {
	t.Helper()
	s := &stub{replies: replies}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	api := bedrockruntime.New(bedrockruntime.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(srv.URL),
		HTTPClient:   srv.Client(),
		Retryer:      aws.NopRetryer{},
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret"}, nil
		}),
	})
	return bedrock.New(api).Model(modelID), s
}

func converse(content, stop string) reply {
	return reply{body: `{"output":{"message":{"role":"assistant","content":` + content + `}},"stopReason":"` + stop + `","usage":{"inputTokens":12,"outputTokens":5,"totalTokens":17}}`}
}

func scenario(name string) []reply {
	switch name {
	case aitest.ScenarioText:
		return []reply{converse(`[{"text":"Hello, Fletch."}]`, "end_turn")}
	case aitest.ScenarioStream:
		return []reply{{events: [][2]string{
			{"messageStart", `{"role":"assistant"}`},
			{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"1 2 3"}}`},
			{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":" 4 5"}}`},
			{"contentBlockStop", `{"contentBlockIndex":0}`},
			{"messageStop", `{"stopReason":"end_turn"}`},
			{"metadata", `{"usage":{"inputTokens":11,"outputTokens":9,"totalTokens":20},"metrics":{"latencyMs":5}}`},
		}}}
	case aitest.ScenarioTools:
		return []reply{
			converse(`[{"toolUse":{"toolUseId":"tooluse_1","name":"get_weather","input":{"city":"Paris"}}}]`, "tool_use"),
			converse(`[{"text":"It is 21°C and sunny in Paris."}]`, "end_turn"),
		}
	case aitest.ScenarioObject:
		return []reply{converse(`[{"text":"{\"name\":\"Paris\",\"country\":\"France\",\"population\":2100000}"}]`, "end_turn")}
	case aitest.ScenarioRateLimited:
		return []reply{{status: 429, errType: "ThrottlingException", body: "Too many requests"}}
	}
	return []reply{{status: 400, errType: "ValidationException", body: "The provided model identifier is invalid."}}
}

func TestContract(t *testing.T) {
	aitest.ModelContract(t, func(t *testing.T, name string) ai.Model {
		t.Helper()
		m, _ := newModel(t, scenario(name)...)
		return m
	})
}

func TestWireFormat(t *testing.T) {
	m, s := newModel(t, scenario(aitest.ScenarioTools)...)
	temp := 0.2
	res, err := ai.GenerateText(context.Background(), m, ai.Messages{ai.User("What is the weather in Paris?")},
		ai.WithTools(aitest.WeatherTool()), ai.WithMaxSteps(3), ai.WithSystem("Be brief."), ai.WithTemperature(temp), ai.WithMaxTokens(256))
	if err != nil {
		t.Fatal(err)
	}
	if res.Text() != "It is 21°C and sunny in Paris." || res.Usage.Input != 24 {
		t.Errorf("res = %q %+v", res.Text(), res.Usage)
	}
	if s.paths[0] != "/model/"+modelID+"/converse" || !strings.HasPrefix(s.auth[0], "AWS4-HMAC-SHA256 Credential=AKIDTEST/") {
		t.Errorf("path %s auth %s", s.paths[0], s.auth[0])
	}
	first, _ := json.Marshal(s.bodies[0])
	for _, want := range []string{`"system":[{"text":"Be brief."}]`, `"maxTokens":256`, `"temperature":0.2`, `"name":"get_weather"`, `"inputSchema":{"json":{`} {
		if !strings.Contains(string(first), want) {
			t.Errorf("first request lacks %s: %s", want, first)
		}
	}
	second, _ := json.Marshal(s.bodies[1]["messages"])
	for _, want := range []string{`"toolUse":{"input":{"city":"Paris"},"name":"get_weather","toolUseId":"tooluse_1"}`, `"toolResult":{"content":[{"json":{`, `"status":"success"`, `"toolUseId":"tooluse_1"`} {
		if !strings.Contains(string(second), want) {
			t.Errorf("second request lacks %s: %s", want, second)
		}
	}
}

func TestStructuredOutputAndToolStream(t *testing.T) {
	m, s := newModel(t, scenario(aitest.ScenarioObject)...)
	if _, _, err := ai.GenerateObject[aitest.ContractCity](context.Background(), m, ai.User("capital")); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(s.bodies[0]["outputConfig"])
	if !strings.Contains(string(out), `"type":"json_schema"`) || !strings.Contains(string(out), `\"population\"`) {
		t.Errorf("outputConfig = %s", out)
	}

	m, _ = newModel(t, reply{events: [][2]string{
		{"messageStart", `{"role":"assistant"}`},
		{"contentBlockStart", `{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"t1","name":"get_weather"}}}`},
		{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"toolUse":{"input":"{\"city\":"}}}`},
		{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"toolUse":{"input":"\"Paris\"}"}}}`},
		{"contentBlockStop", `{"contentBlockIndex":0}`},
		{"messageStop", `{"stopReason":"tool_use"}`},
		{"metadata", `{"usage":{"inputTokens":3,"outputTokens":2,"totalTokens":5},"metrics":{"latencyMs":1}}`},
	}})
	var kinds []string
	var final *ai.Response
	for e, err := range m.Stream(context.Background(), &ai.Request{Messages: []ai.Message{ai.User("weather")}, Tools: []ai.Tool{aitest.WeatherTool()}}) {
		if err != nil {
			t.Fatal(err)
		}
		switch x := e.(type) {
		case ai.ToolCallStart:
			kinds = append(kinds, "start")
		case ai.ToolCallDelta:
			kinds = append(kinds, "delta")
		case ai.ToolCallEnd:
			kinds = append(kinds, "end:"+string(x.Call.Args))
		case ai.Finish:
			final = x.Response
		}
	}
	if strings.Join(kinds, ",") != `start,delta,delta,end:{"city":"Paris"}` || final == nil || final.FinishReason != ai.FinishToolCalls || final.Usage.Input != 3 {
		t.Errorf("events %v final %+v", kinds, final)
	}
}

func TestErrorMapping(t *testing.T) {
	for _, c := range []struct {
		r    reply
		want error
	}{
		{reply{status: 400, errType: "ValidationException", body: "Input is too long for requested model."}, ai.ErrContextLength},
		{reply{status: 503, errType: "ServiceUnavailableException", body: "busy"}, ai.ErrOverloaded},
		{reply{status: 403, errType: "AccessDeniedException", body: "no access"}, ai.ErrInvalidRequest},
	} {
		m, _ := newModel(t, c.r)
		_, err := m.Generate(context.Background(), &ai.Request{Messages: []ai.Message{ai.User("hi")}})
		var pe *ai.ProviderError
		if !errors.Is(err, c.want) || !errors.As(err, &pe) || pe.Provider != "bedrock" || pe.Code != c.r.errType {
			t.Errorf("%s: %v", c.r.errType, err)
		}
	}
	m, _ := newModel(t)
	if _, err := m.Generate(context.Background(), &ai.Request{Messages: []ai.Message{ai.User("hi", ai.Image{URL: "https://x/y.png"})}}); !errors.Is(err, ai.ErrInvalidRequest) {
		t.Errorf("image URL: %v", err)
	}
}
