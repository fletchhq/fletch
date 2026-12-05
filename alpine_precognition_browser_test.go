package fletch_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch"
	alpinert "github.com/fletchhq/fletch/elements/alpine/rt"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/router/secure"
)

type precogSignup struct {
	router.Public
	router.FormErrors
	Email string `form:"email" validate:"required,min=5"`
	Plan  string `form:"plan" validate:"oneof=free pro"`
}

func (in *precogSignup) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }

const precogPage = `<form method="post" action="/signup" x-data="fletchPrecognition" data-precognition-debounce="20">
  <input id="email" name="email">
  <select id="plan" name="plan"><option value="gold">gold</option><option value="pro">pro</option></select>
  <span id="email-err" x-text="errors.email"></span>
  <span id="plan-err" x-text="errors.plan"></span>
  <span id="email-state" x-text="isValid('email') ? 'valid' : (hasError('email') ? 'invalid' : 'idle')"></span>
  <span id="busy" x-text="validating"></span>
</form>`

// TestBrowserAlpinePrecognition drives fletchPrecognition on @alpinejs/csp
// under the strict default CSP: typing in a field validates only that
// field against the form's own typed route, whose handler never runs.
func TestBrowserAlpinePrecognition(t *testing.T) {
	findChrome(t)
	var handled atomic.Int32
	app := fletch.New(fletch.WithAlpine(), fletch.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/form", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8">`)
			_ = alpinert.Tags("").Render(req.Context(), w)
			_, _ = io.WriteString(w, `</head><body>`+precogPage+`</body></html>`)
		}))
		router.PostForm(r, "", "/signup", func(*router.Ctx, *precogSignup) (*router.PageResult, error) {
			handled.Add(1)
			return &router.PageResult{Location: "/done"}, nil
		})
	}))
	srv := httptest.NewServer(secure.New(secure.Default())(app.Handler()))
	t.Cleanup(srv.Close)

	page := launchChrome(t)
	page.recordProblems()
	page.call("Page.navigate", map[string]any{"url": srv.URL + "/form"})
	page.waitFor("component ready", `document.querySelector("#email-state")?.textContent`, "idle")

	typeEmail := func(v string) {
		page.eval(`(() => { const e = document.querySelector("#email"); e.value = ` + strconv.Quote(v) + `; e.dispatchEvent(new Event("input", { bubbles: true })); return ""; })()`)
	}
	typeEmail("ab")
	page.waitFor("422 shows the field's error", `document.querySelector("#email-err").textContent`, "must be at least 5 characters")
	page.waitFor("field marked invalid", `document.querySelector("#email-state").textContent`, "invalid")
	if got := page.eval(`document.querySelector("#plan-err").textContent`); got != "" {
		t.Fatalf("an untouched field got an error: %q", got)
	}

	typeEmail("ann@example.com")
	page.waitFor("204 clears the error", `document.querySelector("#email-state").textContent + "|" + document.querySelector("#email-err").textContent`, "valid|")
	page.waitFor("no request in flight", `document.querySelector("#busy").textContent`, "false")

	page.eval(`(() => { const p = document.querySelector("#plan"); p.dispatchEvent(new Event("change", { bubbles: true })); return ""; })()`)
	page.waitFor("change validates the select", `document.querySelector("#plan-err").textContent`, "must be one of free, pro")

	if n := handled.Load(); n != 0 {
		t.Fatalf("the route handler ran %d times for Precognition requests", n)
	}
	page.noProblems()
}
