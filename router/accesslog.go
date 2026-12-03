package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"time"
)

type patternKey struct{}

type patternHolder struct{ pattern string }

type requestIDKey struct{}

// RequestIDHeader is the header RequestID reads and writes.
const RequestIDHeader = "X-Request-Id"

// RequestID returns middleware that gives every request an ID: the incoming
// X-Request-Id when it is 1 to 128 visible ASCII characters, else a new random
// one. The ID is set on the response and stored in the request context for
// RequestIDFromContext and AccessLog.
func RequestID() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get(RequestIDHeader)
			if !validRequestID(id) {
				var b [12]byte
				_, _ = rand.Read(b[:])
				id = hex.EncodeToString(b[:])
			}
			w.Header().Set(RequestIDHeader, id)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
		})
	}
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x21 || id[i] > 0x7e {
			return false
		}
	}
	return true
}

// RequestIDFromContext returns the ID RequestID stored, or "".
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// AccessLog returns middleware that logs one line per request to logger
// after it completes: method, route pattern, status, duration, response
// bytes, and request ID. It logs the matched route pattern, such as
// "/users/{id}", and never the raw path or query string, which can carry
// identifiers or secrets. A request that matched no route logs route
// "unmatched". Level is Error for 5xx, Warn for 4xx, Info otherwise. The
// request ID comes from RequestID, else the incoming X-Request-Id header
// when valid. A nil logger uses slog.Default.
//
// It works with Router.Use and when wrapped around a Router.
func AccessLog(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			holder := &patternHolder{}
			r = r.WithContext(context.WithValue(r.Context(), patternKey{}, holder))
			sw := &logRecorder{statusRecorder: statusRecorder{ResponseWriter: w}}
			finished := false
			defer func() {
				l := logger
				if l == nil {
					l = slog.Default()
				}
				status := sw.code()
				if !finished && sw.status == 0 {
					status = http.StatusInternalServerError
				}
				route := holder.pattern
				if c, ok := r.Context().Value(ctxKey{}).(*Ctx); ok && route == "" {
					route = c.pattern
				}
				if route == "" {
					route = "unmatched"
				}
				id := RequestIDFromContext(r.Context())
				if id == "" {
					if h := r.Header.Get(RequestIDHeader); validRequestID(h) {
						id = h
					} else if h := w.Header().Get(RequestIDHeader); validRequestID(h) {
						id = h
					}
				}
				level := slog.LevelInfo
				switch {
				case status >= 500:
					level = slog.LevelError
				case status >= 400:
					level = slog.LevelWarn
				}
				attrs := []slog.Attr{
					slog.String("method", r.Method),
					slog.String("route", route),
					slog.Int("status", status),
					slog.Duration("duration", time.Since(start)),
					slog.Int64("bytes", sw.bytes),
				}
				if id != "" {
					attrs = append(attrs, slog.String("request_id", id))
				}
				l.LogAttrs(r.Context(), level, "http request", attrs...)
			}()
			next.ServeHTTP(sw, r)
			finished = true
		})
	}
}

type logRecorder struct {
	statusRecorder
	bytes int64
}

func (w *logRecorder) Write(b []byte) (int, error) {
	n, err := w.statusRecorder.Write(b)
	w.bytes += int64(n)
	return n, err
}
