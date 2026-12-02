package live_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/live"
)

// eager emits to every subscriber during Subscribe, before Mount returns.
type eager struct{}

func (eager) Subscribe(ctx context.Context, fn func(string)) (func(), error) {
	fn("early")
	return func() {}, nil
}

type eagerBoard struct{ board }

func (b *eagerBoard) Mount(c *live.Ctx) error {
	b.mounts.Add(1)
	return live.Subscribe(c, eager{}, func(c *live.Ctx, note string) error {
		b.Notes = append(b.Notes, note)
		return nil
	})
}

// Run with -race: the dead render must not read the session's render while
// the session goroutine replaces it with the subscription's update.
func TestImmediateSubscriptionDoesNotRaceDeadRender(t *testing.T) {
	h := newBoardHarness(t)
	h.srv.Config.Handler.(*http.ServeMux).Handle("/eager", live.New(func() live.Component {
		return &eagerBoard{board{topic: h.topic, mounts: &h.mounts}}
	}))
	var body string
	for range 20 {
		res, err := http.Get(h.srv.URL + "/eager")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		body = string(b)
	}
	if !strings.Contains(body, "<p><!--f0-->") {
		t.Fatalf("dead render:\n%s", body)
	}
}
