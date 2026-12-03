package fletch

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/fletchhq/fletch/router"
)

// WithOpenAPI serves spec, an OpenAPI document such as the one fletch gen
// openapi writes, at GET /openapi.json. Use ServeOpenAPI for another path.
func WithOpenAPI(spec []byte) Option { return func(a *App) { a.openapi = spec } }

// ServeOpenAPI serves spec at GET path, with an ETag so clients revalidate
// cheaply. Call it before the app serves its first request.
func (a *App) ServeOpenAPI(path string, spec []byte) {
	sum := sha256.Sum256(spec)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	body := bytes.Clone(spec)
	a.router.Handle(http.MethodGet, path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, "openapi.json", time.Time{}, bytes.NewReader(body))
	}), router.WithName("fletch.openapi"))
}
