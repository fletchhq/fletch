package ailive

import (
	"context"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
)

// feedEvent is a followed event, or the error that ended following.
type feedEvent struct {
	agent.TurnEvent
	Err error
}

// feed follows one turn for live.Subscribe and hands its events over in
// frames: text deltas wait up to the frame length, so a fast model costs
// one render per frame instead of one per token.
type feed struct {
	a     *agent.Agent
	turn  agent.TurnID
	after int64
	frame time.Duration
}

func (f *feed) Subscribe(ctx context.Context, fn func([]feedEvent)) (func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	events := make(chan feedEvent)
	go func() {
		defer close(events)
		for e, err := range f.a.Follow(ctx, f.turn, f.after) {
			select {
			case events <- feedEvent{TurnEvent: e, Err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		tick := time.NewTicker(f.frame)
		defer tick.Stop()
		var buf []feedEvent
		flush := func() {
			if len(buf) > 0 {
				fn(buf)
				buf = nil
			}
		}
		for {
			select {
			case e, ok := <-events:
				if !ok {
					flush()
					return
				}
				buf = append(buf, e)
				if !isDelta(e.Event) {
					flush()
				}
			case <-tick.C:
				flush()
			case <-ctx.Done():
				return
			}
		}
	}()
	return cancel, nil
}

// isDelta reports whether e is streamed text that can wait for the frame.
func isDelta(e ai.Event) bool {
	switch e.(type) {
	case ai.TextDelta, ai.ReasoningDelta, ai.ToolCallDelta:
		return true
	}
	return false
}
