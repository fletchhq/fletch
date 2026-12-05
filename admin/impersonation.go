package admin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/crest"
)

const impersonationExit = "/_impersonation/exit"

// serveImpersonationExit ends the caller's impersonation and sends them to
// the panel. It runs before the panel gate: leaving an impersonation only
// ever drops privileges, and the impersonated user may lack panel access.
func (p *Panel) serveImpersonationExit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if !p.csrfOK(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	err := p.imp.Stop(w, r)
	switch {
	case err == nil, errors.Is(err, auth.ErrNotImpersonating):
	case errors.Is(err, auth.ErrUnauthenticated):
		if p.loginURL != "" {
			http.Redirect(w, r, p.loginURL, http.StatusSeeOther)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	default:
		slog.ErrorContext(r.Context(), "admin: ending impersonation failed", "panel", p.id, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, p.path, http.StatusSeeOther)
}

// impersonationForbidden answers a page request from an impersonated user
// without panel access with the shell and its exit banner, so the admin
// behind it is not stuck.
func (p *Panel) impersonationForbidden(w http.ResponseWriter, r *http.Request) {
	sh := p.shell(r, "Forbidden", nil, crest.RawString(`<p>The user you are acting as cannot open this panel. Exit the impersonation to return to your own account.</p>`))
	sh.Nav = nil
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	if err := sh.Render(r.Context(), w); err != nil {
		slog.ErrorContext(r.Context(), "admin: rendering the impersonation page failed", "panel", p.id, "err", err)
	}
}

// ImpersonationAudit adapts rec to auth.NewImpersonation's record func.
// Each event's Actor is the real user, Resource is "user/<target>", and
// Metadata holds target, reason, and, for a denial, error.
func ImpersonationAudit(rec audit.Recorder) func(ctx context.Context, e auth.ImpersonationEvent) error {
	return func(ctx context.Context, e auth.ImpersonationEvent) error {
		ev := audit.Event{
			Actor: e.Actor, Action: e.Action, Resource: "user/" + e.Target, Outcome: audit.Success, IP: e.IP, Time: e.Time,
			Metadata: map[string]any{"target": e.Target},
		}
		if e.Reason != "" {
			ev.Metadata["reason"] = e.Reason
		}
		if e.Err != nil {
			ev.Outcome = audit.Denied
			ev.Metadata["error"] = e.Err.Error()
		}
		return audit.Record(audit.WithRecorder(ctx, rec), ev)
	}
}
