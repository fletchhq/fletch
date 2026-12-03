package fletch

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/router"
)

// WithAudit records every request to a typed route that runs an Authorize
// (not router.Public) in rec: action "route.<name>" (or the method and
// pattern of an unnamed route), the path as the resource, the caller as
// the actor, and outcome denied for 401 and 403, failure for 5xx, and
// success otherwise. rec is also put in every request's context, so
// handlers call audit.Record for their own events. Without it nothing is
// recorded and nothing is added to requests.
func WithAudit(rec audit.Recorder) Option { return func(a *App) { a.auditRec = rec } }

type patternKey struct{}

// routerObserver is the router's Observer: the WithObservability one, plus
// the matched pattern in the request context when WithAudit needs it.
func (a *App) routerObserver() router.Observer {
	var o router.Observer
	if a.obs != nil {
		o = a.obs.RouterObserver()
	}
	if a.auditRec == nil {
		return o
	}
	return patternObserver{o}
}

type patternObserver struct{ next router.Observer }

func (p patternObserver) StartRequest(ctx context.Context, method, pattern string) (context.Context, func(int, error)) {
	ctx = context.WithValue(ctx, patternKey{}, pattern)
	if p.next == nil {
		return ctx, func(int, error) {}
	}
	return p.next.StartRequest(ctx, method, pattern)
}

// auditedRoutes maps "METHOD pattern" of the routes WithAudit records to
// their audit action.
func (a *App) auditedRoutes() map[string]string {
	a.auditOnce.Do(func() {
		a.audited = map[string]string{}
		for _, r := range a.router.RouteTable() {
			if r.Authorize == nil || r.Authorize.Public {
				continue
			}
			action := "route." + r.Name
			if r.Name == "" {
				action = "route." + r.Method + " " + r.Path
			}
			a.audited[r.Method+" "+r.Path] = action
		}
	})
	return a.audited
}

func (a *App) auditMiddleware(next http.Handler) http.Handler {
	return audit.Middleware(a.auditRec)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pattern, _ := r.Context().Value(patternKey{}).(string)
		action, ok := a.auditedRoutes()[r.Method+" "+pattern]
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		sw := &auditWriter{ResponseWriter: w}
		defer func() {
			if v := recover(); v != nil {
				sw.status = http.StatusInternalServerError
				a.recordRoute(r, action, pattern, sw.code())
				panic(v)
			}
			a.recordRoute(r, action, pattern, sw.code())
		}()
		next.ServeHTTP(sw, r)
	}))
}

func (a *App) recordRoute(r *http.Request, action, pattern string, status int) {
	outcome := audit.Success
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		outcome = audit.Denied
	case status >= 500:
		outcome = audit.Failure
	}
	ev := audit.Event{
		Actor: a.auditActor(r), Action: action, Resource: r.URL.Path, Outcome: outcome,
		RequestID: RequestIDFrom(r.Context()),
		Metadata:  map[string]any{"method": r.Method, "route": pattern, "status": status},
	}
	if err := audit.Record(r.Context(), ev); err != nil {
		slog.Error("fletch: audit record failed", "action", action, "request_id", ev.RequestID, "error", err)
	}
}

// auditActor is the authenticated subject of r: the one middleware stored,
// else what the app's Authenticator says.
func (a *App) auditActor(r *http.Request) string {
	if u, ok := auth.User(r.Context()); ok {
		return u
	}
	if u, err := a.auth.Authenticate(r); err == nil {
		return u
	}
	return ""
}

type auditWriter struct {
	http.ResponseWriter
	status int
}

func (w *auditWriter) code() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *auditWriter) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *auditWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *auditWriter) Flush() { http.NewResponseController(w.ResponseWriter).Flush() }

func (w *auditWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
