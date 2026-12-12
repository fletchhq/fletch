package live

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"fletch.page/live/client"
	"github.com/coder/websocket"
)

// PushEvent sends a named event with a JSON-encodable payload to the
// client, with the diff of the action or Mount that called it. The runtime
// hands it to the handleEvent callbacks of data-f-hook hooks and dispatches
// a "fletch:event:<name>" DOM event on the live root, with the payload as
// its detail.
func (c *Ctx) PushEvent(name string, payload any) error {
	if c.s == nil {
		return errors.New("live: PushEvent needs the *live.Ctx of a session")
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	c.s.pushed = append(c.s.pushed, []any{name, json.RawMessage(b)})
	return nil
}

// Redirect sends the client to u once the current action or Mount returns.
// During the dead render it answers 303 See Other instead. u must be a
// relative URL or an http(s) URL.
func (c *Ctx) Redirect(u string) error {
	if !safeRedirect(u) {
		return errors.New("live: Redirect needs a relative or http(s) URL")
	}
	if c.s == nil {
		return errors.New("live: Redirect needs the *live.Ctx of a session")
	}
	c.s.redirect = u
	return nil
}

func safeRedirect(u string) bool {
	if u == "" || strings.ContainsAny(u, "\\\r\n\t") {
		return false
	}
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "" && p.Opaque == "" || p.Scheme == "http" || p.Scheme == "https")
}

// takePushed returns the "e" value of the next frame, or nil.
func (s *session) takePushed() [][]any {
	p := s.pushed
	s.pushed = nil
	return p
}

// withPushed adds the session's pushed events to frame f.
func (s *session) withPushed(f map[string]any) map[string]any {
	if p := s.takePushed(); len(p) > 0 {
		f["e"] = p
	}
	return f
}

// flushRedirect sends a pending redirect to an attached client.
func (s *session) flushRedirect() {
	if s.redirect == "" || s.conn == nil {
		return
	}
	s.write(mustJSON(map[string]any{"t": "redirect", "to": s.redirect}))
	s.redirect = ""
}

// EventHandler is implemented by views that take events a data-f-hook hook
// sends with this.pushEvent(name, payload). It runs on the session's
// goroutine like an action, then the session pushes a diff.
type EventHandler interface {
	HandleEvent(c *Ctx, name string, payload json.RawMessage) error
}

// HeadProvider is implemented by views that set the page's <title>, meta,
// and Open Graph tags. Head runs once after Mount on the dead render; a
// WithLayout reads it with Head(r), and the default layout writes it in
// <head>.
type HeadProvider interface {
	Head() template.HTML
}

type headKey struct{}

// Head returns the head HTML of the Live view that the dead render r is
// for, or "" when the view sets none.
func Head(r *http.Request) template.HTML {
	h, _ := r.Context().Value(headKey{}).(template.HTML)
	return h
}

// WithNonce sets how the dead render finds the request's CSP nonce, which
// it puts on the runtime <script> tag, so a strict script-src 'nonce-...'
// policy allows it.
func WithNonce(fn func(*http.Request) string) Option { return func(h *Handler) { h.nonce = fn } }

// WithSignalNames writes data-f-signals, a JSON object from each signal's
// Go field name to its id, on the live root of every dead render for which
// fn reports true, when the view implements slot.SignalNamer (Crest
// generates it). Client code such as the $fletch Alpine plugin uses it to
// address a signal by name. fletch.WithAlpine turns it on for an app.
func WithSignalNames(fn func(*http.Request) bool) Option {
	return func(h *Handler) { h.signalNames = fn }
}

// WithEndpoint writes data-f-endpoint on the live root, so the runtime
// attaches to path instead of the page's own URL.
func WithEndpoint(path string) Option { return func(h *Handler) { h.endpoint = path } }

// EmbedHTML returns an empty live root that attaches to the Live handler
// at endpoint, plus the runtime script tag. Put it in a page that is not
// itself Live, such as a cached server-rendered page: the runtime joins
// endpoint and the view mounts there, rendering into the root. nonce is the
// page's CSP nonce, or "".
func EmbedHTML(endpoint, nonce string) template.HTML {
	return EmbedHTMLWith(endpoint, nonce)
}

type embedConfig struct {
	inner template.HTML
	csrf  string
}

// EmbedOption configures a root rendered by EmbedHTMLWith.
type EmbedOption func(*embedConfig)

// WithEmbedHTML inserts trusted, already escaped markup verbatim. The first
// mount replaces it. Never convert untrusted input to template.HTML.
func WithEmbedHTML(inner template.HTML) EmbedOption {
	return func(c *embedConfig) { c.inner = inner }
}

// WithEmbedCSRF sets the root's token for SSE joins and event POSTs. An
// empty token leaves the runtime's meta tag fallback in effect. Never cache
// HTML containing a session's token.
func WithEmbedCSRF(token string) EmbedOption {
	return func(c *embedConfig) { c.csrf = token }
}

// EmbedHTMLWith renders the same root and script as EmbedHTML with optional
// fallback markup and CSRF token. The last setting for each option wins.
// With a nonempty token, use a trusted same-origin root-relative endpoint;
// an invalid endpoint returns empty HTML.
func EmbedHTMLWith(endpoint, nonce string, opts ...EmbedOption) template.HTML {
	var cfg embedConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	csrf := ""
	if cfg.csrf != "" {
		if !localEmbedEndpoint(endpoint) {
			return ""
		}
		csrf = ` data-f-csrf="` + html.EscapeString(cfg.csrf) + `"`
	}
	return template.HTML(`<div data-f-live data-f-endpoint="` + html.EscapeString(endpoint) + `"` + csrf + `>` + string(cfg.inner) + `</div>` + scriptTag(client.Path(), nonce))
}

func localEmbedEndpoint(endpoint string) bool {
	if !strings.HasPrefix(endpoint, "/") || strings.HasPrefix(endpoint, "//") {
		return false
	}
	// Parse leaves query escapes unchecked. Check the whole decoded reference
	// for malformed escapes and ambiguous separators before emitting a token.
	decoded, err := url.PathUnescape(endpoint)
	if err != nil || strings.HasPrefix(decoded, "//") || strings.Contains(decoded, `\`) || strings.IndexFunc(decoded, unicode.IsControl) >= 0 {
		return false
	}
	_, err = url.Parse(endpoint)
	return err == nil
}

func scriptTag(src, nonce string) string {
	tag := `<script type="module" src="` + html.EscapeString(src) + `"`
	if nonce != "" {
		tag += ` nonce="` + html.EscapeString(nonce) + `"`
	}
	return tag + `></script>`
}

// closeMsg ends a session from outside its goroutine: the client gets frame
// (when set), its connection is closed with code, and the session ends.
type closeMsg struct {
	frame  []byte
	code   websocket.StatusCode
	reason string
	change string
	done   chan struct{}
}

// closeWith runs on the session's goroutine. The close handshake runs on
// its own, so a client that does not answer cannot hold up a shutdown.
func (s *session) closeWith(m closeMsg) {
	defer close(m.done)
	if conn := s.conn; conn != nil {
		if m.frame != nil {
			_ = conn.write(s.ctx, 0, m.frame)
		}
		go conn.close(m.code, m.reason)
	}
	s.h.end(s, m.change)
}

// closeSessions sends m to every session in list and waits until each has
// closed or ctx is done. A session that cannot take the message in time is
// ended without telling its client.
func (h *Handler) closeSessions(ctx context.Context, list []*session, m closeMsg) error {
	var wg sync.WaitGroup
	for _, s := range list {
		wg.Go(func() {
			sm := m
			sm.done = make(chan struct{})
			if !s.post(ctx, sm) {
				h.end(s, m.change)
				return
			}
			select {
			case <-sm.done:
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()
	return ctx.Err()
}

// Shutdown closes every session for a graceful stop: WebSockets close with
// 1001 Going Away and SSE streams end, so clients reconnect, to another
// replica behind the load balancer, and remount with Recover. New joins are
// refused from now on. It returns once every session closed, or with ctx's
// error.
func (h *Handler) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	h.closing = true
	list := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		list = append(list, s)
	}
	h.mu.Unlock()
	return h.closeSessions(ctx, list, closeMsg{code: websocket.StatusGoingAway, reason: "server shutting down", change: SessionExpire})
}

func (h *Handler) shuttingDown() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closing
}

// CodeSessionRevoked is the err code a client gets when EvictBinding ends
// its session.
const CodeSessionRevoked = "W6013"

// EvictBinding ends every session whose WithSessionBinding key is key, such
// as the id of an auth session that was logged out or revoked: the client
// gets err W6013 and its connection closes with 1008. It returns how many
// sessions it ended. An empty key matches nothing.
func (h *Handler) EvictBinding(key string) int {
	if key == "" {
		return 0
	}
	h.mu.Lock()
	var list []*session
	for _, s := range h.sessions {
		if s.bind == key {
			list = append(list, s)
		}
	}
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = h.closeSessions(ctx, list, closeMsg{
		frame: errFrame(0, map[string]string{"code": CodeSessionRevoked, "msg": "session revoked"}),
		code:  websocket.StatusPolicyViolation, reason: "session revoked", change: SessionEvict,
	})
	return len(list)
}
