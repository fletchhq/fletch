package ai

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/ai/schema"
)

// The error classes every driver maps provider errors to. Match them with
// errors.Is.
var (
	ErrRateLimited         = errors.New("ai: rate limited")
	ErrOverloaded          = errors.New("ai: provider overloaded")
	ErrInsufficientCredits = errors.New("ai: insufficient credits")
	ErrContextLength       = errors.New("ai: context length exceeded")
	ErrInvalidRequest      = errors.New("ai: invalid request")
	ErrContentFiltered     = errors.New("ai: content filtered")
	ErrStopped             = errors.New("ai: stopped by middleware")
)

// ProviderError is an error a provider returned.
type ProviderError struct {
	Provider string
	Model    string
	// Code is the provider's error code or type, when it sends one.
	Code    string
	Message string
	Status  int
	// RetryAfter is how long the provider asked to wait, or 0.
	RetryAfter time.Duration
	// Err is one of the sentinel errors.
	Err error
}

func (e *ProviderError) Error() string {
	var b strings.Builder
	b.WriteString(e.Provider)
	if e.Model != "" {
		b.WriteString("/" + e.Model)
	}
	b.WriteString(": ")
	if e.Err != nil {
		b.WriteString(strings.TrimPrefix(e.Err.Error(), "ai: "))
	}
	if e.Status != 0 {
		fmt.Fprintf(&b, " (HTTP %d", e.Status)
		if e.Code != "" {
			b.WriteString(", " + e.Code)
		}
		b.WriteString(")")
	}
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	return b.String()
}

// Unwrap returns the sentinel error.
func (e *ProviderError) Unwrap() error { return e.Err }

// StatusError builds the ProviderError for an HTTP error status, reading
// Retry-After from h. Drivers refine Err when the body says more, such as
// a context-length or quota error.
func StatusError(provider, model string, status int, h http.Header, code, msg string) *ProviderError {
	e := &ProviderError{Provider: provider, Model: model, Status: status, Code: code, Message: msg, RetryAfter: retryAfter(h)}
	switch {
	case status == http.StatusTooManyRequests:
		e.Err = ErrRateLimited
	case status == http.StatusPaymentRequired:
		e.Err = ErrInsufficientCredits
	case status >= 500:
		e.Err = ErrOverloaded
	case status == http.StatusRequestEntityTooLarge:
		e.Err = ErrContextLength
	default:
		e.Err = ErrInvalidRequest
	}
	return e
}

func retryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	for _, k := range []string{"Retry-After-Ms", "retry-after-ms"} {
		if v := h.Get(k); v != "" {
			if ms, err := strconv.ParseFloat(v, 64); err == nil && ms > 0 {
				return time.Duration(ms * float64(time.Millisecond))
			}
		}
	}
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 {
		return time.Duration(s * float64(time.Second))
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// Failoverable reports whether another model may be tried after err: a
// rate limit, an overload, or exhausted credits. It is false for invalid
// requests, context-length errors, schema errors, guardrail trips, and
// stops.
func Failoverable(err error) bool {
	return errors.Is(err, ErrRateLimited) || errors.Is(err, ErrOverloaded) || errors.Is(err, ErrInsufficientCredits)
}

// SchemaError is structured output that still broke its schema after the
// repair turns. It never triggers failover.
type SchemaError struct {
	Schema string
	// Text is the model's last answer.
	Text     string
	Problems []schema.Problem
	Err      error
}

func (e *SchemaError) Error() string {
	return "ai: output does not match schema " + e.Schema + ": " + strings.TrimPrefix(e.Err.Error(), "schema: ")
}

func (e *SchemaError) Unwrap() error { return e.Err }

// GuardrailError is a guardrail's refusal. It never triggers failover.
type GuardrailError struct {
	Name   string
	Reason string
	// Stage is "input", "output", or "tool".
	Stage string
}

func (e *GuardrailError) Error() string {
	return fmt.Sprintf("ai: guardrail %s refused the %s: %s", e.Name, e.Stage, e.Reason)
}

// ToolCallError is a tool call whose arguments are not valid for the tool.
// The first one in a run is sent back to the model as the tool's result so
// it can repair the call; another one ends the run with this error.
type ToolCallError struct {
	Tool string
	Args json.RawMessage
	Err  error
}

func (e *ToolCallError) Error() string {
	return fmt.Sprintf("ai: tool %s: invalid arguments: %v", e.Tool, e.Err)
}

func (e *ToolCallError) Unwrap() error { return e.Err }

type stopError struct{ reason string }

func (e *stopError) Error() string { return "ai: stopped by middleware: " + e.reason }
func (e *stopError) Unwrap() error { return ErrStopped }

// Stop returns an error that ends a run; it matches ErrStopped. Middleware
// returns it to end a run on purpose.
func Stop(reason string) error { return &stopError{reason: reason} }
