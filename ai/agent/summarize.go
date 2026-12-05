package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/fletchhq/fletch/ai"
)

const summarizeSystem = "Summarize the conversation below for the assistant that continues it. Keep names, numbers, decisions, open questions, and what tools returned. Write plain prose, at most 300 words."

// summaryCacheSize bounds the summaries Summarize keeps, so a long-lived
// agent does not summarize the same history on every step.
const summaryCacheSize = 128

// Summarize compacts long conversations. When a step would send more than
// after messages, the older ones are summarized by m and replaced by the
// summary, which is put in front of the first kept user message; the last
// after/2 or so messages are kept as they are, starting at a user message
// so no tool call is split from its result. The stored thread is not
// changed. Add it with WithMiddleware.
func Summarize(after int, m ai.Model) ai.Middleware {
	keep := max(after/2, 1)
	var mu sync.Mutex
	cache := map[string]string{}
	return func(next ai.StepFunc) ai.StepFunc {
		return func(ctx context.Context, s *ai.Step) (*ai.StepResult, error) {
			msgs := s.Request.Messages
			if len(msgs) <= after {
				return next(ctx, s)
			}
			cut := len(msgs) - keep
			for cut > 0 && msgs[cut].Role != ai.RoleUser {
				cut--
			}
			if cut == 0 {
				return next(ctx, s)
			}
			transcript := renderTranscript(msgs[:cut])
			sum := sha256.Sum256([]byte(transcript))
			key := hex.EncodeToString(sum[:])
			mu.Lock()
			summary, ok := cache[key]
			mu.Unlock()
			if !ok {
				res, err := ai.GenerateText(ctx, m, ai.User(transcript), ai.WithSystem(summarizeSystem))
				if err != nil {
					return nil, fmt.Errorf("agent: summarize: %w", err)
				}
				summary = res.Text()
				mu.Lock()
				if len(cache) >= summaryCacheSize {
					clear(cache)
				}
				cache[key] = summary
				mu.Unlock()
			}
			first := msgs[cut]
			first.Parts = append([]ai.Part{ai.Text{Text: "Summary of the earlier conversation:\n" + summary + "\n\n"}}, first.Parts...)
			req := s.Request.Clone()
			req.Messages = append([]ai.Message{first}, msgs[cut+1:]...)
			s.Request = req
			return next(ctx, s)
		}
	}
}

func renderTranscript(msgs []ai.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		for _, p := range m.Parts {
			switch x := p.(type) {
			case ai.Text:
				fmt.Fprintf(&b, "%s: %s\n", m.Role, x.Text)
			case ai.ToolCall:
				fmt.Fprintf(&b, "%s called %s(%s)\n", m.Role, x.Name, x.Args)
			case ai.ToolResult:
				fmt.Fprintf(&b, "%s returned %s\n", x.Name, x.Output)
			}
		}
	}
	return b.String()
}
