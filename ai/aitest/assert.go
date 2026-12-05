package aitest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
)

// CallMatcher checks one tool call.
type CallMatcher struct {
	desc  string
	match func(c ai.ToolCall) bool
}

// ArgsEqual matches a call whose arguments equal want as JSON values.
func ArgsEqual(want string) CallMatcher {
	return CallMatcher{desc: "args " + want, match: func(c ai.ToolCall) bool { return JSONEqual(string(c.Args), want) }}
}

// JSONEqual reports whether a and b hold equal JSON values.
func JSONEqual(a, b string) bool {
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return bytes.Equal([]byte(a), []byte(b))
	}
	return reflect.DeepEqual(x, y)
}

// AssertToolCalled fails t unless m asked for a call of tool name that
// matches every matcher.
func AssertToolCalled(t testing.TB, m *Model, name string, ms ...CallMatcher) {
	t.Helper()
	var seen []string
	for _, c := range m.ToolCalls() {
		if c.Name != name {
			continue
		}
		ok := true
		for _, mt := range ms {
			ok = ok && mt.match(c)
		}
		if ok {
			return
		}
		seen = append(seen, string(c.Args))
	}
	var want []string
	for _, mt := range ms {
		want = append(want, mt.desc)
	}
	if len(seen) == 0 {
		t.Errorf("aitest: tool %s was not called", name)
		return
	}
	t.Errorf("aitest: tool %s was called with %v; want %s", name, seen, strings.Join(want, ", "))
}

// PromptMatcher checks one request.
type PromptMatcher struct {
	desc  string
	match func(r *ai.Request) bool
}

// Contains matches a request whose system prompt or any message text
// contains s.
func Contains(s string) PromptMatcher {
	return PromptMatcher{desc: fmt.Sprintf("contains %q", s), match: func(r *ai.Request) bool {
		if strings.Contains(r.System, s) {
			return true
		}
		for _, m := range r.Messages {
			if strings.Contains(m.Text(), s) {
				return true
			}
		}
		return false
	}}
}

// AssertPrompted fails t unless some request m received matches every
// matcher.
func AssertPrompted(t testing.TB, m *Model, ms ...PromptMatcher) {
	t.Helper()
	reqs := m.Requests()
	for _, r := range reqs {
		ok := true
		for _, mt := range ms {
			ok = ok && mt.match(r)
		}
		if ok {
			return
		}
	}
	var want []string
	for _, mt := range ms {
		want = append(want, mt.desc)
	}
	t.Errorf("aitest: none of %d requests %s", len(reqs), strings.Join(want, " and "))
}
