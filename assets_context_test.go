package fletch

import (
	"net/http"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/router"
)

// TestRequestContextCarriesTheAssetResolver: a template component such as
// assets.ViteTags finds the app's resolver in the request context.
func TestRequestContextCarriesTheAssetResolver(t *testing.T) {
	r := assets.ImportMap(fstest.MapFS{"manifest.json": {Data: []byte(`{"entries":{"js/app.js":{"url":"/assets/js/app.1.js"}}}`)}})
	app := New(
		WithAssets(r),
		WithRoutes(func(rt *router.Router) {
			rt.Handle(http.MethodGet, "/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				got, ok := assets.FromContext(req.Context())
				if !ok || got != r {
					http.Error(w, "no resolver", http.StatusInternalServerError)
					return
				}
				_ = (assets.ImportMapTags{Entry: "app"}).Render(req.Context(), w)
			}))
		}),
	)
	rec := get(app, "/")
	if want := `<script type="importmap">{"imports":{"app":"/assets/js/app.1.js"}}</script>` + "\n" +
		`<link rel="modulepreload" href="/assets/js/app.1.js">` + "\n" + `<script type="module">import "app";</script>`; rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("GET / = %d %q", rec.Code, rec.Body.String())
	}
}
