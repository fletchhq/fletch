package fletch

import "github.com/fletchhq/fletch/config"

// WithConfigReport keeps a redacted copy of r, the provenance report of
// config.LoadWithReport, for tools such as the dev dashboard and AX.
func WithConfigReport(r *config.Report) Option {
	return func(a *App) { a.configReport = r.Redacted() }
}

// ConfigReport returns the redacted report given to WithConfigReport, or
// nil.
func (a *App) ConfigReport() *config.Report { return a.configReport }
