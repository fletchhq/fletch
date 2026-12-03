package fletch

import (
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/config"
)

// WithConfigReport keeps a redacted copy of r, the provenance report of
// config.LoadWithReport, for tools such as the dev dashboard and AX.
func WithConfigReport(r *config.Report) Option {
	return func(a *App) { a.configReport = r.Redacted() }
}

// ConfigReport returns the redacted report given to WithConfigReport, or
// nil.
func (a *App) ConfigReport() *config.Report { return a.configReport }

func configInspect(r *config.Report) ax.ConfigInspect {
	r = r.Redacted()
	out := ax.ConfigInspect{Env: r.Env, LoadedFiles: r.LoadedFiles, Entries: make([]ax.ConfigEntry, len(r.Entries))}
	for i, e := range r.Entries {
		out.Entries[i] = ax.ConfigEntry(e)
	}
	return out
}
