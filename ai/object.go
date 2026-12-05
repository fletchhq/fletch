package ai

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"

	"github.com/fletchhq/fletch/ai/schema"
)

// GenerateObject asks the model for JSON matching T's schema, validates the
// answer, and decodes it. Invalid output is sent back with the validation
// errors up to WithRepair times (default 1); after that the error is a
// *SchemaError, which never triggers failover.
func GenerateObject[T any](ctx context.Context, m Model, p Prompt, opts ...Option) (T, *Response, error) {
	var zero T
	s, err := schema.For[T]()
	if err != nil {
		return zero, nil, errors.Join(ErrInvalidRequest, err)
	}
	r, err := newRun(m, newConfig(opts), OpGenerateObject, nil)
	if err != nil {
		return zero, nil, err
	}
	r.output = s
	ctx = r.begin(ctx)
	msgs := p.promptMessages()
	for attempt := 0; ; attempt++ {
		res, err := r.loop(ctx, msgs)
		if err != nil || res.FinishReason == FinishApproval {
			r.finish(res, err)
			return zero, res, err
		}
		v, verr := schema.Decode[T](s, res.Text())
		if verr == nil {
			r.finish(res, nil)
			return v, res, nil
		}
		if attempt >= r.cfg.repair {
			serr := schemaError(s, res.Text(), verr)
			r.finish(res, serr)
			return zero, res, serr
		}
		r.notice(ctx, Notice{Kind: NoticeRepair, Step: len(r.steps) - 1, Reason: verr.Error(), Err: verr})
		msgs = append(r.msgs, repairPrompt(verr))
	}
}

func schemaError(s *schema.Schema, text string, err error) *SchemaError {
	e := &SchemaError{Schema: s.Name, Text: text, Err: err}
	var ve *schema.ValidationError
	if errors.As(err, &ve) {
		e.Problems = ve.Problems
	}
	return e
}

func repairPrompt(err error) Message {
	return User("Your answer did not match the required JSON schema: " + strings.TrimPrefix(err.Error(), "schema: ") +
		". Answer again with only the corrected JSON.")
}

// Partial is a snapshot of a streamed object. Value holds what the JSON
// so far decodes to; Done is set once, on the last snapshot, after the
// whole answer validated.
type Partial[T any] struct {
	Value T
	// Text is the JSON received so far for the current attempt.
	Text string
	Done bool
	// Response is set on the last snapshot.
	Response *Response
}

// StreamObject is GenerateObject as a stream of partial values. A snapshot
// is yielded whenever the decoded value changes. A repair attempt starts
// again from an empty value.
func StreamObject[T any](ctx context.Context, m Model, p Prompt, opts ...Option) iter.Seq2[Partial[T], error] {
	return func(yield func(Partial[T], error) bool) {
		s, err := schema.For[T]()
		if err != nil {
			yield(Partial[T]{}, errors.Join(ErrInvalidRequest, err))
			return
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var text strings.Builder
		last := ""
		stopped := false
		r, err := newRun(m, newConfig(opts), OpStreamObject, func(e Event) bool {
			if stopped {
				return false
			}
			switch x := e.(type) {
			case TextDelta:
				text.WriteString(x.Text)
			case StepFinish:
				// A step that called tools did not answer; the next one does.
				if len(x.Step.Message.ToolCalls()) > 0 {
					text.Reset()
					last = ""
				}
				return true
			default:
				return true
			}
			fixed, ok := completeJSON(schema.StripFence(text.String()))
			if !ok || fixed == last {
				return true
			}
			var v T
			if json.Unmarshal([]byte(fixed), &v) != nil {
				return true
			}
			last = fixed
			if !yield(Partial[T]{Value: v, Text: text.String()}, nil) {
				stopped = true
				cancel()
				return false
			}
			return true
		})
		if err != nil {
			yield(Partial[T]{}, err)
			return
		}
		r.output = s
		ctx = r.begin(ctx)
		msgs := p.promptMessages()
		for attempt := 0; ; attempt++ {
			text.Reset()
			last = ""
			res, err := r.loop(ctx, msgs)
			if stopped {
				r.finish(res, errStreamStopped)
				return
			}
			if err != nil {
				r.finish(res, err)
				yield(Partial[T]{}, err)
				return
			}
			if res.FinishReason == FinishApproval {
				r.finish(res, nil)
				yield(Partial[T]{Text: res.Text(), Done: true, Response: res}, nil)
				return
			}
			v, verr := schema.Decode[T](s, res.Text())
			if verr == nil {
				r.finish(res, nil)
				yield(Partial[T]{Value: v, Text: res.Text(), Done: true, Response: res}, nil)
				return
			}
			if attempt >= r.cfg.repair {
				serr := schemaError(s, res.Text(), verr)
				r.finish(res, serr)
				yield(Partial[T]{}, serr)
				return
			}
			r.notice(ctx, Notice{Kind: NoticeRepair, Step: len(r.steps) - 1, Reason: verr.Error(), Err: verr})
			msgs = append(r.msgs, repairPrompt(verr))
		}
	}
}

// completeJSON closes a JSON prefix so it parses: it closes an open string
// value and the open arrays and objects, and drops a trailing key, comma,
// or unfinished literal. It returns false when nothing usable remains.
func completeJSON(s string) (string, bool) {
	type frame struct {
		obj bool
		// cut is where the text may end with this frame open: after the
		// opening bracket or the last complete member.
		cut int
	}
	var stack []frame
	inStr, esc := false, false
	strStart := 0
	keyStr := false
	// expectKey is true inside an object where a key (or }) comes next.
	expectKey := false
	safe := -1 // end of the last complete top-level value
	i := 0
	for i < len(s) {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
				if !keyStr && len(stack) > 0 {
					stack[len(stack)-1].cut = i + 1
				} else if !keyStr && len(stack) == 0 {
					safe = i + 1
				}
			}
			i++
			continue
		}
		switch c {
		case '"':
			inStr, strStart = true, i
			keyStr = expectKey
			if expectKey {
				expectKey = false
			}
		case '{', '[':
			stack = append(stack, frame{obj: c == '{', cut: i + 1})
			expectKey = c == '{'
		case '}', ']':
			if len(stack) == 0 {
				return "", false
			}
			stack = stack[:len(stack)-1]
			expectKey = false
			if len(stack) > 0 {
				stack[len(stack)-1].cut = i + 1
			} else {
				safe = i + 1
			}
		case ',':
			if len(stack) > 0 && stack[len(stack)-1].obj {
				expectKey = true
			}
		case ':':
		case ' ', '\t', '\n', '\r':
		default:
			// A number or literal: complete once a delimiter follows it.
			j := i
			for j < len(s) && !strings.ContainsRune(",]} \t\n\r", rune(s[j])) {
				j++
			}
			if j < len(s) {
				if len(stack) > 0 {
					stack[len(stack)-1].cut = j
				} else {
					safe = j
				}
			} else if len(stack) == 0 {
				if json.Valid([]byte(s[i:j])) {
					safe = j
				}
			}
			i = j
			continue
		}
		i++
	}
	if len(stack) == 0 {
		if safe < 0 {
			return "", false
		}
		return s[:safe], true
	}
	var b strings.Builder
	top := &stack[len(stack)-1]
	end := top.cut
	if inStr && !keyStr {
		// Keep the open string value, closed, unless its escape is cut.
		body := s[strStart:]
		if esc {
			body = body[:len(body)-1]
		}
		if k := strings.LastIndex(body, `\u`); k >= 0 && len(body)-k < 6 {
			body = body[:k]
		}
		b.WriteString(s[:strStart])
		b.WriteString(body)
		b.WriteByte('"')
	} else {
		b.WriteString(strings.TrimRight(s[:end], " \t\n\r,"))
	}
	out := b.String()
	for k := len(stack) - 1; k >= 0; k-- {
		out = strings.TrimRight(out, " \t\n\r")
		out = strings.TrimSuffix(out, ",")
		if strings.HasSuffix(out, ":") {
			// A key with no value: drop the key.
			out = dropDanglingKey(out)
		}
		if stack[k].obj {
			out += "}"
		} else {
			out += "]"
		}
	}
	if !json.Valid([]byte(out)) {
		return "", false
	}
	return out, true
}

// dropDanglingKey removes a trailing `"key":` (and the comma before it).
func dropDanglingKey(s string) string {
	s = strings.TrimSuffix(strings.TrimRight(s, " \t\n\r"), ":")
	s = strings.TrimRight(s, " \t\n\r")
	if !strings.HasSuffix(s, `"`) {
		return s
	}
	for k := len(s) - 2; k >= 0; k-- {
		if s[k] == '"' && (k == 0 || s[k-1] != '\\') {
			s = strings.TrimRight(s[:k], " \t\n\r")
			return strings.TrimSuffix(s, ",")
		}
	}
	return s
}
