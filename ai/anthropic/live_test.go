//go:build live

package anthropic_test

import (
	"cmp"
	"os"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/anthropic"
)

// TestLiveSmoke calls the real API: go test -tags live with
// ANTHROPIC_API_KEY set (and ANTHROPIC_MODEL to pick the model).
func TestLiveSmoke(t *testing.T) {
	k := os.Getenv("ANTHROPIC_API_KEY")
	if k == "" {
		t.Skip("ANTHROPIC_API_KEY is not set")
	}
	m := anthropic.New(k).Model(cmp.Or(os.Getenv("ANTHROPIC_MODEL"), "claude-haiku-5-5"))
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
