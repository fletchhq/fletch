//go:build live

package gemini_test

import (
	"cmp"
	"os"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/gemini"
)

// TestLiveSmoke calls the real API: go test -tags live with GEMINI_API_KEY
// set (and GEMINI_MODEL to pick the model).
func TestLiveSmoke(t *testing.T) {
	k := os.Getenv("GEMINI_API_KEY")
	if k == "" {
		t.Skip("GEMINI_API_KEY is not set")
	}
	m := gemini.New(k).Model(cmp.Or(os.Getenv("GEMINI_MODEL"), "gemini-2.5-flash"))
	res, err := ai.GenerateText(ctx, m, ai.User("Reply with exactly: pong"), ai.WithMaxTokens(256))
	if err != nil {
		t.Fatal(err)
	}
	if res.Text() == "" || res.Usage.Input == 0 {
		t.Errorf("res = %+v", res)
	}
	if _, err := ai.Collect(ai.StreamText(ctx, m, ai.User("Say hi"), ai.WithMaxTokens(256))); err != nil {
		t.Fatal(err)
	}
}
