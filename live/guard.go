package live

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// StatusError is a Mount error that answers with an HTTP status instead of
// 500: return &live.StatusError{Code: 404} for an unknown record. The dead
// render and an SSE join answer with that exact status. A WebSocket cannot
// change its status after the upgrade, so a join that remounts gets an err
// frame with code W0<status> (W0404) and the socket closes. Any error with an
// HTTPStatus() int method counts too, so a router status error works without
// this package importing the router.
type StatusError struct {
	Code    int
	Message string
	Err     error
}

func (e *StatusError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Code)
	}
	if e.Err != nil {
		return msg + ": " + e.Err.Error()
	}
	return msg
}

func (e *StatusError) Unwrap() error { return e.Err }

// HTTPStatus returns the status the error answers with.
func (e *StatusError) HTTPStatus() int { return e.Code }

// statusOf reports the HTTP status of a 4xx or 5xx status error in err's
// chain, and the text to show with it.
func statusOf(err error) (code int, text string, ok bool) {
	var se interface{ HTTPStatus() int }
	if !errors.As(err, &se) {
		return 0, "", false
	}
	code = se.HTTPStatus()
	if code < 400 || code > 599 {
		return 0, "", false
	}
	var st *StatusError
	if errors.As(err, &st) && st.Message != "" {
		return code, st.Message, true
	}
	return code, http.StatusText(code), true
}

// Session is what an EventAuthorizer sees of the session an event arrived on.
type Session struct{ s *session }

// ID is the session id. It is not the signed sid the client holds.
func (s *Session) ID() string { return s.s.id }

// View is the type name of the view.
func (s *Session) View() string { return s.s.view }

// Request is the HTTP request that created or last attached the session.
func (s *Session) Request() *http.Request { return s.s.vctx.req }

// Event is a client event as an EventAuthorizer sees it, before its action
// runs.
type Event struct {
	// Handler is the handler ref the client invoked.
	Handler string
	// Ref is the client's event number.
	Ref int
	// Form is the form submitted with the event, or nil.
	Form url.Values
	// Push is the name a data-f-hook hook gave this.pushEvent; Handler is
	// then empty.
	Push string
}

// EventRejection is the error an EventAuthorizer returns to refuse an event
// with a W-code the client receives. Any other error is refused with W0403.
type EventRejection struct {
	// Code is a W-code such as "W0403". An invalid code becomes W0403.
	Code    string
	Message string
}

func (e *EventRejection) Error() string { return e.Code + ": " + e.Message }

var wCode = regexp.MustCompile(`^W\d{4}$`)

// Codes of events the guards refuse.
const (
	CodeEventRejected = "W0403"
	CodeRateLimited   = "W0429"
)

// WithEventLimit allows each session n events per interval, refilled
// continuously (a token bucket that starts full). An event over the limit
// is answered with an err frame, code W0429 and the milliseconds to wait in
// "retry_ms", and its action does not run; the session stays up and the
// client's optimistic ops for the event roll back. n <= 0 disables the limit.
func WithEventLimit(n int, per time.Duration) Option {
	return func(h *Handler) { h.eventLimit, h.eventPer = n, per }
}

// EventAuthorizer decides whether an event may run. A nil return allows it.
// It runs on the session's goroutine, before the action, with the view's
// *Ctx. An *EventRejection refuses the event with its own W-code; any other
// error refuses it with W0403 and a fixed message, so internal errors do not
// reach the client. The session stays up.
type EventAuthorizer func(ctx context.Context, s *Session, ev Event) error

// WithEventAuthorizer sets the hook every event passes through.
func WithEventAuthorizer(fn EventAuthorizer) Option {
	return func(h *Handler) { h.authorizer = fn }
}

// WithClock sets the clock of the event limiter, for deterministic tests.
// Pass the app's clock so a limiter and the rest of the app agree.
func WithClock(now func() time.Time) Option {
	return func(h *Handler) {
		if now != nil {
			h.now = now
		}
	}
}

// WithRequestID tells Live how to name a request in its error log. The
// default reads the X-Request-ID header.
func WithRequestID(fn func(*http.Request) string) Option {
	return func(h *Handler) { h.requestID = fn }
}

// WithDevErrors makes a failed Mount answer 500 with the error text and an
// X-Fletch-Live-Error header, which `fletch dev` turns into its error
// overlay. Never enable it in production: the text is internal.
func WithDevErrors(on bool) Option { return func(h *Handler) { h.devErrors = on } }

// DevErrorHeader marks a mount failure response that carries its error text.
const DevErrorHeader = "X-Fletch-Live-Error"

type bucket struct {
	tokens float64
	last   time.Time
	init   bool
}

// take spends one token and reports whether there was one, else how long
// until there is.
func (b *bucket) take(now time.Time, n int, per time.Duration) (ok bool, retry time.Duration) {
	capacity := float64(n)
	if !b.init {
		b.tokens, b.last, b.init = capacity, now, true
	}
	if el := now.Sub(b.last); el > 0 {
		b.tokens = min(capacity, b.tokens+float64(el)/float64(per)*capacity)
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / capacity * float64(per))
}

// admit applies the event limit and the authorizer. It returns the err
// frame body to send when the event is refused.
func (s *session) admit(m evtMsg) map[string]string {
	h := s.h
	if h.eventLimit > 0 && h.eventPer > 0 {
		if ok, retry := s.events.take(h.now(), h.eventLimit, h.eventPer); !ok {
			return map[string]string{
				"code": CodeRateLimited, "msg": "too many events",
				"retry_ms": strconv.FormatInt(retry.Milliseconds()+1, 10),
			}
		}
	}
	if h.authorizer == nil {
		return nil
	}
	err := s.call(func() error {
		return h.authorizer(s.vctx, &Session{s}, Event{Handler: m.h, Ref: m.ref, Form: m.form, Push: m.push})
	})
	if err == nil {
		return nil
	}
	var rej *EventRejection
	if errors.As(err, &rej) {
		code, msg := rej.Code, rej.Message
		if !wCode.MatchString(code) {
			code = CodeEventRejected
		}
		if msg == "" {
			msg = "event rejected"
		}
		return map[string]string{"code": code, "msg": msg}
	}
	return map[string]string{"code": CodeEventRejected, "msg": "event rejected"}
}
