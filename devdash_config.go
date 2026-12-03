package fletch

import (
	"net/http"

	"github.com/fletchhq/fletch/config"
)

// config answers GET /api/config with the app's redacted configuration
// report: where each value came from, never a secret.
func (d *dashboard) config(w http.ResponseWriter, _ *http.Request) {
	out := map[string]any{"configured": false, "env": "", "loaded_files": []string{}, "entries": []any{}}
	if rep := d.app.ConfigReport().Redacted(); rep != nil {
		out["configured"] = true
		out["env"] = rep.Env
		out["loaded_files"] = nonNil(rep.LoadedFiles)
		entries := rep.Entries
		if entries == nil {
			entries = []config.Entry{}
		}
		out["entries"] = entries
	}
	writeDashJSON(w, http.StatusOK, out)
}
