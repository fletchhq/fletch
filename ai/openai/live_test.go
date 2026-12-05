//go:build live

package openai_test

import (
	"cmp"
	"os"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/openai"
)

// TestLiveSmoke calls the real API: go test -tags live with
// OPENAI_API_KEY set (and OPENAI_MODEL to pick the model).
func TestLiveSmoke(t *testing.T) {
	k := os.Getenv("OPENAI_API_KEY")
	if k == "" {
		t.Skip("OPENAI_API_KEY is not set")
	}
	m := openai.New(k).Model(cmp.Or(os.Getenv("OPENAI_MODEL"), "gpt-5.4-mini"))
	res, err := ai.GenerateText(ctx, m, ai.User("Reply with exactly: pong"), ai.WithMaxTokens(64))
	if err != nil {
		t.Fatal(err)
	}
	if res.Text() == "" || res.Usage.Input == 0 {
		t.Errorf("res = %+v", res)
	}
	if _, err := ai.Collect(ai.StreamText(ctx, m, ai.User("Say hi"), ai.WithMaxTokens(64))); err != nil {
		t.Fatal(err)
	}
}
