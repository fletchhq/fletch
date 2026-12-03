// Package obs traces and measures a Fletch app: OpenTelemetry spans for
// HTTP requests, Live mounts and events, Quiver jobs, and SQL statements,
// correlated through the context, and Prometheus metrics served as text.
// It plugs into the stdlib-only observer hooks of router, live, quiver, and
// data, and into fletch.WithObservability.
package obs

import (
	"fmt"
	"net/http"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

// ScopeName is the instrumentation scope of every span obs starts.
const ScopeName = "github.com/fletchhq/fletch/obs"

type config struct {
	tp            trace.TracerProvider
	metricsPath   string
	redactErr     func(error) string
	dropQueryText bool
	xray          bool
}

// Option configures New.
type Option func(*config)

// WithTracerProvider sets where spans go. Default: the global provider of
// go.opentelemetry.io/otel at the time New runs.
func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(c *config) {
		if tp != nil {
			c.tp = tp
		}
	}
}

// WithMetricsPath makes fletch.WithObservability serve the metrics at
// path, such as "/metrics". Default: not served; mount MetricsHandler
// yourself, for example behind auth or on an internal port.
func WithMetricsPath(path string) Option { return func(c *config) { c.metricsPath = path } }

// WithErrorRedactor makes every span record fn(err) instead of the error's
// own text, which can carry patient or card data (a constraint violation
// echoing a value, say). The error's type is not recorded either.
func WithErrorRedactor(fn func(error) string) Option { return func(c *config) { c.redactErr = fn } }

// WithDropQueryText leaves db.query.text off SQL spans, for databases whose
// statements can inline sensitive literals.
func WithDropQueryText() Option { return func(c *config) { c.dropQueryText = true } }

// WithXRay makes Middleware also read the AWS X-Amzn-Trace-Id header when a
// request has no W3C traceparent, so traces continue from an ALB or API
// Gateway that only speaks X-Ray.
func WithXRay() Option { return func(c *config) { c.xray = true } }

// Provider is the tracing and metrics provider. It is safe for concurrent
// use.
type Provider struct {
	cfg     config
	tracer  trace.Tracer
	metrics *metrics
}

// New returns a Provider. It does no I/O.
func New(opts ...Option) *Provider {
	cfg := config{}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.tp == nil {
		cfg.tp = otel.GetTracerProvider()
	}
	return &Provider{cfg: cfg, tracer: cfg.tp.Tracer(ScopeName), metrics: newMetrics()}
}

// MetricsHandler serves the metrics in the Prometheus text format, version
// 0.0.4.
func (p *Provider) MetricsHandler() http.Handler { return p.metrics }

// MetricsPath is the path given to WithMetricsPath, or "".
func (p *Provider) MetricsPath() string { return p.cfg.metricsPath }

// Describe reports the provider for fletch ax inspect. Nothing it reports
// is secret.
func (p *Provider) Describe() (provider string, settings map[string]string) {
	settings = map[string]string{"tracer_provider": fmt.Sprintf("%T", p.cfg.tp)}
	if p.cfg.metricsPath != "" {
		settings["metrics_path"] = p.cfg.metricsPath
	}
	if p.cfg.redactErr != nil {
		settings["error_redactor"] = "true"
	}
	if p.cfg.dropQueryText {
		settings["db_query_text"] = "dropped"
	}
	if p.cfg.xray {
		settings["xray_propagation"] = "true"
	}
	return "obs.opentelemetry+prometheus", settings
}
