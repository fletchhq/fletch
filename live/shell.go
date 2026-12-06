package live

import (
	"bytes"
	"context"
	"encoding/json"
	"html"
	"net/http"
	"strconv"

	"github.com/fletchhq/fletch/crest/slot"
)

// Protocol is the wire protocol version. The runtime sends it in its join
// as "v"; a join whose v differs is refused with CodeProtocol. It changes
// whenever a frame changes incompatibly.
const Protocol = 2

// CodeProtocol is the err code of a join refused for its protocol version.
const CodeProtocol = "W6015"

// Shell asks a dead render for a shell: a session-free page that a static
// site serves and that joins Endpoint at run time.
type Shell struct {
	// Endpoint is the URL the shell joins, absolute for a backend on
	// another origin.
	Endpoint string
	// Credentials makes the runtime send cookies with its cross-origin
	// requests.
	Credentials bool
	// Empty skips Mount: the shell is an empty root until it joins.
	Empty bool
	// Build identifies the backend build that rendered the shell.
	Build string
}

type shellKey struct{}

// WithShell returns ctx asking the Live handler that serves it for a shell.
func WithShell(ctx context.Context, s Shell) context.Context {
	return context.WithValue(ctx, shellKey{}, s)
}

func shellFrom(ctx context.Context) (Shell, bool) {
	s, ok := ctx.Value(shellKey{}).(Shell)
	return s, ok
}

// IsShell reports whether ctx, such as the *Ctx of Mount, renders a shell.
// A view can then skip per-user work and render a skeleton.
func IsShell(ctx context.Context) bool {
	if c, ok := ctx.(*Ctx); ok && c.s != nil && c.s.shell {
		return true
	}
	_, ok := shellFrom(ctx)
	return ok
}

type trustedOriginKey struct{}

// TrustOrigin returns ctx marking the request's Origin as already checked
// by the caller against its own allowlist, so the handler accepts it from
// any host.
func TrustOrigin(ctx context.Context) context.Context {
	return context.WithValue(ctx, trustedOriginKey{}, true)
}

func originTrusted(r *http.Request) bool {
	ok, _ := r.Context().Value(trustedOriginKey{}).(bool)
	return ok
}

// WithBuildID sets the build id written on shells and sent in probe frames.
func WithBuildID(id string) Option { return func(h *Handler) { h.build = id } }

// serveShell writes a shell: Mount runs once, unless sh.Empty, and the
// session ends with the render. The page carries no sid, CSRF token, or
// cookie, so it may be cached and served to anyone.
func (h *Handler) serveShell(w http.ResponseWriter, r *http.Request, sh Shell) {
	var out slot.Rendered
	if !sh.Empty {
		s := newSession(h, r)
		s.shell = true
		s.vctx.Context = WithShell(s.vctx.Context, sh)
		err := s.observe(h.startMount(r.Context(), s.view), func() error { return s.comp.Mount(s.vctx) })
		if err == nil {
			out, err = s.render()
		}
		s.close()
		if err != nil {
			h.logMountError(r, s.view, err)
			h.mountFailed(w, err)
			return
		}
		if s.redirect != "" {
			http.Redirect(w, r, s.redirect, http.StatusSeeOther)
			return
		}
		if hp, ok := s.comp.(HeadProvider); ok {
			if head := hp.Head(); head != "" {
				r = r.WithContext(context.WithValue(r.Context(), headKey{}, head))
			}
		}
	}
	var body bytes.Buffer
	sig, _ := json.Marshal(signalPatch(nil, out.Signals))
	body.WriteString(`<div data-f-live data-f-sid="" data-f-endpoint="` + html.EscapeString(sh.Endpoint) + `" data-f-fp="` + out.Fingerprint + `" data-f-sig="` + html.EscapeString(string(sig)) + `" data-f-proto="` + strconv.Itoa(Protocol) + `"`)
	if sh.Build != "" {
		body.WriteString(` data-f-build="` + html.EscapeString(sh.Build) + `"`)
	}
	if sh.Credentials {
		body.WriteString(` data-f-cred="include"`)
	}
	body.WriteString(`>`)
	if !sh.Empty {
		_ = slot.WriteHTML(&body, &out)
	}
	nonce := ""
	if h.nonce != nil {
		nonce = h.nonce(r)
	}
	body.WriteString(`</div>` + scriptTag(h.runtimeURL, nonce))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
	_ = h.layout(w, r, body.Bytes())
}

func protocolMsg(v int) string {
	return "runtime protocol " + strconv.Itoa(v) + ", backend " + strconv.Itoa(Protocol) + ": redeploy the static site"
}

// protocolOK reports whether a join's version is served. A join without v
// is from a client that predates the field.
func protocolOK(v int) bool { return v == 0 || v == Protocol }

func (h *Handler) probeFrame() []byte {
	return mustJSON(map[string]any{"t": "probe", "proto": Protocol, "build": h.build})
}

// Fingerprint returns the root template fingerprint of the handler's view.
// It is structural, so a fresh view rendered without Mount has it; ok is
// false when that render fails.
func (h *Handler) Fingerprint() (fp string, ok bool) {
	h.fpOnce.Do(func() {
		defer func() { _ = recover() }()
		s := newSession(h, &http.Request{})
		defer s.close()
		if out, err := s.render(); err == nil {
			h.fp = out.Fingerprint
		}
	})
	return h.fp, h.fp != ""
}

// Transports lists the transports the handler serves: "sse", "ws".
func (h *Handler) Transports() []string {
	switch h.transport {
	case TransportWebSocket:
		return []string{"ws"}
	case TransportSSE:
		return []string{"sse"}
	}
	return []string{"sse", "ws"}
}
