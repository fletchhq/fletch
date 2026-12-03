package obs

import (
	"context"
	"encoding/hex"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Middleware continues the caller's trace: it reads the W3C traceparent and
// tracestate headers (and, with WithXRay, X-Amzn-Trace-Id) into the request
// context, so the server span RouterObserver starts is a child of the
// caller's span. fletch.WithObservability installs it in front of the
// router; wrap the handler with it yourself otherwise.
func (p *Provider) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ctx := p.extract(r.Context(), r.Header); ctx != r.Context() {
				r = r.WithContext(ctx)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (p *Provider) extract(ctx context.Context, h http.Header) context.Context {
	if h.Get("traceparent") != "" {
		if out := traceContext.Extract(ctx, propagation.HeaderCarrier(h)); trace.SpanContextFromContext(out).IsRemote() {
			return out
		}
	}
	if p.cfg.xray {
		if sc, ok := parseXRay(h.Get("X-Amzn-Trace-Id")); ok {
			return trace.ContextWithRemoteSpanContext(ctx, sc)
		}
	}
	return ctx
}

// parseXRay reads "Root=1-<8 hex>-<24 hex>;Parent=<16 hex>;Sampled=<0|1>".
// A header without Parent starts no remote span: X-Ray then has no caller
// segment to join.
func parseXRay(v string) (trace.SpanContext, bool) {
	var root, parent, sampled string
	for part := range strings.SplitSeq(v, ";") {
		k, val, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "Root":
			root = val
		case "Parent":
			parent = val
		case "Sampled":
			sampled = val
		}
	}
	ver, rest, ok := strings.Cut(root, "-")
	if !ok || ver != "1" {
		return trace.SpanContext{}, false
	}
	epoch, unique, ok := strings.Cut(rest, "-")
	if !ok || len(epoch) != 8 || len(unique) != 24 || len(parent) != 16 {
		return trace.SpanContext{}, false
	}
	var tid trace.TraceID
	var sid trace.SpanID
	if _, err := hex.Decode(tid[:], []byte(epoch+unique)); err != nil {
		return trace.SpanContext{}, false
	}
	if _, err := hex.Decode(sid[:], []byte(parent)); err != nil {
		return trace.SpanContext{}, false
	}
	cfg := trace.SpanContextConfig{TraceID: tid, SpanID: sid, Remote: true}
	if sampled == "1" {
		cfg.TraceFlags = trace.FlagsSampled
	}
	sc := trace.NewSpanContext(cfg)
	return sc, sc.IsValid()
}
