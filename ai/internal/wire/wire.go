// Package wire holds the HTTP plumbing the provider drivers share: JSON
// requests, server-sent event parsing, and error decoding.
package wire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/ai"
)

// Post sends body as JSON and returns the response. A status of 400 or
// more is returned as an error from decodeErr, after the body is read.
func Post(ctx context.Context, c *http.Client, url string, header http.Header, body any, decodeErr func(status int, h http.Header, body []byte) error) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ai.ErrInvalidRequest, err)
	}
	return Do(ctx, c, http.MethodPost, url, header, "application/json", bytes.NewReader(b), decodeErr)
}

// Do sends a request with the given body and content type.
func Do(ctx context.Context, c *http.Client, method, url string, header http.Header, contentType string, body io.Reader, decodeErr func(status int, h http.Header, body []byte) error) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		return nil, decodeErr(res.StatusCode, res.Header, b)
	}
	return res, nil
}

// DecodeJSON reads res's body into v and closes it.
func DecodeJSON(res *http.Response, v any) ([]byte, error) {
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return b, fmt.Errorf("decode response: %w", err)
	}
	return b, nil
}

// Event is one server-sent event.
type Event struct {
	Name string
	Data string
}

// Events parses server-sent events from r until EOF.
func Events(r io.Reader) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		var ev Event
		var data []string
		flush := func() bool {
			if len(data) == 0 && ev.Name == "" {
				return true
			}
			ev.Data = strings.Join(data, "\n")
			ok := yield(ev, nil)
			ev, data = Event{}, nil
			return ok
		}
		for sc.Scan() {
			line := strings.TrimSuffix(sc.Text(), "\r")
			if line == "" {
				if !flush() {
					return
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				ev.Name = value
			case "data":
				data = append(data, value)
			}
		}
		if err := sc.Err(); err != nil {
			yield(Event{}, err)
			return
		}
		flush()
	}
}

// ErrorBody is the error envelope OpenAI, Anthropic, and Gemini share in
// shape: {"error": {"message", "type" or "status", "code"}}.
type ErrorBody struct {
	Error struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Status  string          `json:"status"`
		Code    json.RawMessage `json:"code"`
	} `json:"error"`
	// Type is Anthropic's top-level "error".
	Type string `json:"type"`
}

// ParseError returns the provider's message and error code from body.
func ParseError(body []byte) (msg, code string) {
	var e ErrorBody
	if json.Unmarshal(body, &e) != nil {
		return strings.TrimSpace(string(body)), ""
	}
	code = e.Error.Type
	if c := strings.Trim(string(e.Error.Code), `"`); c != "" && c != "null" {
		code = c
	}
	if e.Error.Status != "" {
		code = e.Error.Status
	}
	msg = e.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	return msg, code
}

// ContextLengthHint reports whether a provider message describes a prompt
// that is too long.
func ContextLengthHint(msg, code string) bool {
	m := strings.ToLower(msg + " " + code)
	for _, s := range []string{"context_length", "context length", "context window", "prompt is too long", "maximum context", "too many tokens", "input token count", "exceeds the maximum number of tokens"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// Refine moves err to a more precise sentinel when the code or message
// says so.
func Refine(err *ai.ProviderError) *ai.ProviderError {
	code := strings.ToLower(err.Code)
	switch {
	case ContextLengthHint(err.Message, err.Code):
		err.Err = ai.ErrContextLength
	case strings.Contains(code, "insufficient_quota") || strings.Contains(code, "billing") || strings.Contains(strings.ToLower(err.Message), "credit balance"):
		err.Err = ai.ErrInsufficientCredits
	case strings.Contains(code, "overloaded") || code == "unavailable" || code == "server_error" || code == "api_error" || code == "internal":
		err.Err = ai.ErrOverloaded
	case code == "resource_exhausted" || strings.Contains(code, "rate_limit"):
		err.Err = ai.ErrRateLimited
	case strings.Contains(code, "content_filter") || strings.Contains(code, "content_policy") || strings.Contains(code, "safety"):
		err.Err = ai.ErrContentFiltered
	}
	return err
}

// StatusError builds a refined *ai.ProviderError from an HTTP error.
func StatusError(provider, model string, status int, h http.Header, body []byte) error {
	msg, code := ParseError(body)
	return Refine(ai.StatusError(provider, model, status, h, code, msg))
}

// StreamError builds the error for an error event inside a stream, where
// there is no HTTP status.
func StreamError(provider, model, code, msg string) error {
	e := &ai.ProviderError{Provider: provider, Model: model, Code: code, Message: msg, Err: ai.ErrOverloaded}
	e = Refine(e)
	transient := strings.Contains(strings.ToLower(code), "overloaded") || slices.Contains([]string{"server_error", "unavailable", "api_error", "internal"}, strings.ToLower(code))
	if e.Err == ai.ErrOverloaded && code != "" && !transient {
		e.Err = ai.ErrInvalidRequest
	}
	return e
}

// ErrNoBody is a response with nothing to decode.
var ErrNoBody = errors.New("empty response")

// ArgsJSON returns s as raw JSON arguments, or {} when s is empty.
func ArgsJSON(s string) json.RawMessage {
	if strings.TrimSpace(s) == "" {
		return json.RawMessage("{}")
	}
	return json.RawMessage(s)
}

// Merge copies extra into body, for Request.Provider fields.
func Merge(body map[string]any, extra map[string]any) {
	for k, v := range extra {
		body[k] = v
	}
}

// HostedError is the error for a hosted tool of another provider.
func HostedError(provider string, t ai.HostedTool) error {
	return fmt.Errorf("%w: hosted tool %s belongs to %s, not %s", ai.ErrInvalidRequest, t.Name(), t.HostedBy(), provider)
}
