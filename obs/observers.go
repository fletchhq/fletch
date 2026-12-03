package obs

import (
	"context"
	"database/sql/driver"
	"errors"
	"strconv"
	"time"

	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// RouterObserver traces and counts the requests a router serves. A span
// already in the request's context becomes the parent.
func (p *Provider) RouterObserver() router.Observer { return routerObserver{p} }

// LiveObserver traces Live mounts and actions, and measures sessions. A
// mount's span is a child of the request's span. A session outlives its
// request, so each action starts its own trace.
func (p *Provider) LiveObserver() live.Observer { return liveObserver{p} }

// QuiverObserver traces enqueues and job runs. A job's trace context is
// stored on the job, so its run is a child of its enqueue span when the
// backend keeps Job.Trace.
func (p *Provider) QuiverObserver() quiver.Observer { return quiverObserver{p} }

// DataObserver traces and counts SQL statements. Use it with
// data.OpenObserved or data.ObserveConnector.
func (p *Provider) DataObserver() data.Observer { return dataObserver{p} }

// endSpan records err on span, through the WithErrorRedactor function when
// there is one, and ends it.
func (p *Provider) endSpan(span trace.Span, err error) {
	if err != nil {
		if p.cfg.redactErr != nil {
			msg := p.cfg.redactErr(err)
			span.RecordError(errors.New(msg))
			span.SetStatus(codes.Error, msg)
		} else {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
	}
	span.End()
}

func status(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

type routerObserver struct{ p *Provider }

func (o routerObserver) StartRequest(ctx context.Context, method, pattern string) (context.Context, func(int, error)) {
	name := method
	attrs := []attribute.KeyValue{attribute.String("http.request.method", method)}
	if pattern != "" {
		name += " " + pattern
		attrs = append(attrs, attribute.String("http.route", pattern))
	}
	ctx, span := o.p.tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
	start := time.Now()
	return ctx, func(code int, err error) {
		m := o.p.metrics
		m.httpDuration.observe(time.Since(start).Seconds(), method, pattern)
		m.httpRequests.add(1, method, pattern, strconv.Itoa(code))
		span.SetAttributes(attribute.Int("http.response.status_code", code))
		if err == nil && code >= 500 {
			span.SetStatus(codes.Error, strconv.Itoa(code))
		}
		o.p.endSpan(span, err)
	}
}

type liveObserver struct{ p *Provider }

func (o liveObserver) StartMount(ctx context.Context, view string) (context.Context, func(error)) {
	ctx, span := o.p.tracer.Start(ctx, "live.mount "+view, trace.WithAttributes(attribute.String("live.view", view)))
	return ctx, func(err error) { o.p.endSpan(span, err) }
}

func (o liveObserver) StartEvent(ctx context.Context, view, event string) (context.Context, func(error)) {
	ctx, span := o.p.tracer.Start(ctx, "live.event "+view, trace.WithAttributes(
		attribute.String("live.view", view), attribute.String("live.event", event)))
	start := time.Now()
	return ctx, func(err error) {
		m := o.p.metrics
		m.liveEventDur.observe(time.Since(start).Seconds(), view)
		m.liveEvents.add(1, view, status(err))
		o.p.endSpan(span, err)
	}
}

func (o liveObserver) SessionChanged(view, change string, dActive, dDetached int) {
	m := o.p.metrics
	m.liveActive.add(float64(dActive), view)
	m.liveDetached.add(float64(dDetached), view)
	if change == live.SessionEvict {
		m.liveEvictions.add(1, view)
	}
}

func (o liveObserver) SessionMemory(view string, sessionBytes, dBytes int64) {
	m := o.p.metrics
	if sessionBytes > 0 {
		m.liveSessMem.observe(float64(sessionBytes), view)
	}
	m.liveMemTotal.add(float64(dBytes), view)
}

var traceContext = propagation.TraceContext{}

type quiverObserver struct{ p *Provider }

func (o quiverObserver) StartEnqueue(ctx context.Context, kind string) (context.Context, string, func(error)) {
	ctx, span := o.p.tracer.Start(ctx, "quiver.enqueue "+kind, trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(attribute.String("quiver.job.kind", kind)))
	carrier := propagation.MapCarrier{}
	traceContext.Inject(ctx, carrier)
	return ctx, carrier.Get("traceparent"), func(err error) {
		o.p.metrics.quiverEnqueued.add(1, kind, status(err))
		o.p.endSpan(span, err)
	}
}

func (o quiverObserver) StartJob(ctx context.Context, j *quiver.RawJob) (context.Context, func(error)) {
	if j.Trace != "" {
		ctx = traceContext.Extract(ctx, propagation.MapCarrier{"traceparent": j.Trace})
	}
	ctx, span := o.p.tracer.Start(ctx, "quiver.run "+j.Kind, trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("quiver.job.kind", j.Kind),
			attribute.String("quiver.job.id", j.ID),
			attribute.String("quiver.job.queue", j.Queue),
			attribute.Int("quiver.job.attempt", j.Attempt)))
	start := time.Now()
	return ctx, func(err error) {
		outcome := "succeeded"
		switch {
		case quiver.IsSnooze(err):
			outcome = "snoozed"
		case err != nil && (quiver.IsDiscard(err) || j.Attempt >= j.MaxAttempts):
			outcome = "failed"
		case err != nil:
			outcome = "retried"
		}
		m := o.p.metrics
		m.quiverJobDur.observe(time.Since(start).Seconds(), j.Kind)
		m.quiverJobs.add(1, j.Kind, outcome)
		span.SetAttributes(attribute.String("quiver.job.outcome", outcome))
		o.p.endSpan(span, err)
	}
}

type dataObserver struct{ p *Provider }

func (o dataObserver) StartQuery(ctx context.Context, op, query string) (context.Context, func(error)) {
	attrs := []attribute.KeyValue{attribute.String("db.operation.name", op)}
	if !o.p.cfg.dropQueryText {
		attrs = append(attrs, attribute.String("db.query.text", query))
	}
	ctx, span := o.p.tracer.Start(ctx, "sql."+op, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
	start := time.Now()
	return ctx, func(err error) {
		if errors.Is(err, driver.ErrSkip) {
			span.SetAttributes(attribute.Bool("db.skipped", true))
			span.End()
			return
		}
		m := o.p.metrics
		m.sqlDuration.observe(time.Since(start).Seconds(), op)
		m.sqlQueries.add(1, op, status(err))
		o.p.endSpan(span, err)
	}
}
