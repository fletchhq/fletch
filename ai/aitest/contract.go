package aitest

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
)

// The ModelContract scenarios. A driver's cassette for each one is
// conventionally testdata/cassettes/<scenario>.json.
const (
	ScenarioText           = "text"
	ScenarioStream         = "stream"
	ScenarioTools          = "tools"
	ScenarioObject         = "object"
	ScenarioRateLimited    = "rate_limited"
	ScenarioInvalidRequest = "invalid_request"
)

// Scenarios lists every ModelContract scenario in the order it runs them.
var Scenarios = []string{ScenarioText, ScenarioStream, ScenarioTools, ScenarioObject, ScenarioRateLimited, ScenarioInvalidRequest}

// The prompts of the scenarios. Recordings are made with exactly these.
const (
	PromptText   = "Reply with exactly: Hello, Fletch."
	PromptStream = "Count from 1 to 5, separated by spaces."
	PromptTools  = "What is the weather in Paris? Use the get_weather tool."
	PromptObject = "Give the name, country, and approximate population of the capital of France as JSON."
)

// ContractCity is the structured output of the object scenario.
type ContractCity struct {
	Name       string `json:"name" desc:"City name"`
	Country    string `json:"country"`
	Population int    `json:"population" validate:"min=0"`
}

// WeatherTool is the tool of the tools scenario.
func WeatherTool() ai.Tool {
	type in struct {
		City string `json:"city" desc:"City name"`
	}
	type out struct {
		City         string `json:"city"`
		TemperatureC int    `json:"temperature_c"`
		Conditions   string `json:"conditions"`
	}
	return ai.NewTool("get_weather", "Get the current weather for a city.", func(_ context.Context, i in) (out, error) {
		return out{City: i.City, TemperatureC: 21, Conditions: "sunny"}, nil
	}, ai.ReadOnly())
}

// ModelContract checks that a Model keeps the ai contract: text, streaming
// order, a tool round trip, structured output, error mapping to the
// sentinels, and usage. newModel returns the model for one scenario, so a
// driver can replay a cassette per scenario. The rate_limited model must
// answer HTTP 429 and the invalid_request model HTTP 400.
func ModelContract(t *testing.T, newModel func(t *testing.T, scenario string) ai.Model) {
	t.Helper()
	ctx := context.Background()
	t.Run(ScenarioText, func(t *testing.T) {
		m := newModel(t, ScenarioText)
		res, err := ai.GenerateText(ctx, m, ai.User(PromptText), ai.WithMaxTokens(64))
		if err != nil {
			t.Fatalf("GenerateText: %v", err)
		}
		if !strings.Contains(strings.ToLower(res.Text()), "hello") {
			t.Errorf("text = %q, want it to contain hello", res.Text())
		}
		if res.FinishReason != ai.FinishStop {
			t.Errorf("finish = %q, want %q", res.FinishReason, ai.FinishStop)
		}
		checkUsage(t, res)
		if len(res.Steps) != 1 {
			t.Errorf("steps = %d, want 1", len(res.Steps))
		}
	})
	t.Run(ScenarioStream, func(t *testing.T) {
		m := newModel(t, ScenarioStream)
		var text strings.Builder
		var final *ai.Response
		var kinds []string
		for e, err := range ai.StreamText(ctx, m, ai.User(PromptStream), ai.WithMaxTokens(64)) {
			if err != nil {
				t.Fatalf("StreamText: %v", err)
			}
			if final != nil {
				t.Fatalf("event %T after Finish", e)
			}
			switch x := e.(type) {
			case ai.TextDelta:
				text.WriteString(x.Text)
				kinds = append(kinds, "text")
			case ai.StepFinish:
				kinds = append(kinds, "step")
			case ai.Finish:
				final = x.Response
				kinds = append(kinds, "finish")
			}
		}
		if final == nil {
			t.Fatal("stream ended without Finish")
		}
		if text.Len() == 0 || kinds[0] != "text" {
			t.Fatalf("events = %v, want text deltas first", kinds)
		}
		if n := len(kinds); n < 3 || kinds[n-2] != "step" || kinds[n-1] != "finish" {
			t.Errorf("events = %v, want ... step, finish", kinds)
		}
		if text.String() != final.Text() {
			t.Errorf("deltas joined = %q, Finish text = %q", text.String(), final.Text())
		}
		if !strings.Contains(final.Text(), "3") {
			t.Errorf("text = %q, want a count to 5", final.Text())
		}
		checkUsage(t, final)
	})
	t.Run(ScenarioTools, func(t *testing.T) {
		m := newModel(t, ScenarioTools)
		res, err := ai.GenerateText(ctx, m, ai.User(PromptTools), ai.WithTools(WeatherTool()), ai.WithMaxSteps(3), ai.WithMaxTokens(256))
		if err != nil {
			t.Fatalf("GenerateText: %v", err)
		}
		if len(res.Steps) < 2 {
			t.Fatalf("steps = %d, want a tool step and an answer", len(res.Steps))
		}
		first := res.Steps[0]
		calls := first.Message.ToolCalls()
		if len(calls) == 0 || calls[0].Name != "get_weather" || calls[0].ID == "" {
			t.Fatalf("first step calls = %+v, want get_weather with an ID", calls)
		}
		var args struct{ City string }
		if err := json.Unmarshal(calls[0].Args, &args); err != nil || !strings.Contains(args.City, "Paris") {
			t.Errorf("args = %s, want city Paris", calls[0].Args)
		}
		if first.FinishReason != ai.FinishToolCalls {
			t.Errorf("first step finish = %q, want %q", first.FinishReason, ai.FinishToolCalls)
		}
		if len(first.ToolResults) != 1 || first.ToolResults[0].CallID != calls[0].ID || first.ToolResults[0].IsError {
			t.Errorf("tool results = %+v", first.ToolResults)
		}
		if res.Text() == "" || res.FinishReason != ai.FinishStop {
			t.Errorf("final = %q (%s), want an answer", res.Text(), res.FinishReason)
		}
		var sum ai.Usage
		for _, s := range res.Steps {
			sum = sum.Add(s.Usage)
		}
		if sum != res.Usage {
			t.Errorf("usage = %+v, want the sum of the steps %+v", res.Usage, sum)
		}
		checkUsage(t, res)
	})
	t.Run(ScenarioObject, func(t *testing.T) {
		m := newModel(t, ScenarioObject)
		v, res, err := ai.GenerateObject[ContractCity](ctx, m, ai.User(PromptObject), ai.WithMaxTokens(256))
		if err != nil {
			t.Fatalf("GenerateObject: %v", err)
		}
		if !strings.Contains(v.Name, "Paris") || v.Population <= 0 {
			t.Errorf("object = %+v, want Paris with a population", v)
		}
		checkUsage(t, res)
	})
	t.Run(ScenarioRateLimited, func(t *testing.T) {
		m := newModel(t, ScenarioRateLimited)
		_, err := ai.GenerateText(ctx, m, ai.User(PromptText), ai.WithMaxTokens(64))
		if !errors.Is(err, ai.ErrRateLimited) || !ai.Failoverable(err) {
			t.Fatalf("err = %v, want ai.ErrRateLimited", err)
		}
		var pe *ai.ProviderError
		if !errors.As(err, &pe) || pe.Status != 429 || pe.Provider != m.Provider() {
			t.Errorf("err = %#v, want a *ai.ProviderError with status 429 from %s", err, m.Provider())
		}
	})
	t.Run(ScenarioInvalidRequest, func(t *testing.T) {
		m := newModel(t, ScenarioInvalidRequest)
		_, err := ai.GenerateText(ctx, m, ai.User(PromptText), ai.WithMaxTokens(64))
		if !errors.Is(err, ai.ErrInvalidRequest) || ai.Failoverable(err) {
			t.Fatalf("err = %v, want ai.ErrInvalidRequest", err)
		}
	})
}

func checkUsage(t *testing.T, res *ai.Response) {
	t.Helper()
	if res.Usage.Input <= 0 || res.Usage.Output <= 0 {
		t.Errorf("usage = %+v, want input and output tokens", res.Usage)
	}
}

// ContractModel returns the scripted fake for a ModelContract scenario. It
// shows what each scenario expects and keeps the suite honest.
func ContractModel(scenario string) ai.Model {
	switch scenario {
	case ScenarioText:
		return NewModel(Text("Hello, Fletch."))
	case ScenarioStream:
		return NewModel(Text("1 2 3 4 5"))
	case ScenarioTools:
		return NewModel(CallTool("get_weather", `{"city":"Paris"}`), Text("It is 21°C and sunny in Paris."))
	case ScenarioObject:
		return NewModel(Object(ContractCity{Name: "Paris", Country: "France", Population: 2100000}))
	case ScenarioRateLimited:
		return Fail(ai.ErrRateLimited)
	default:
		return Fail(ai.ErrInvalidRequest)
	}
}
