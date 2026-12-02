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
	tp          trace.TracerProvider
	metricsPath string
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
	return "obs.opentelemetry+prometheus", settings
}
