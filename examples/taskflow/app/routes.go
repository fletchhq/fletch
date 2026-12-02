package app

import (
	"net/http"
	"strconv"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/examples/taskflow/app/api"
	"github.com/fletchhq/fletch/examples/taskflow/app/data"
	"github.com/fletchhq/fletch/examples/taskflow/app/pages"
	"github.com/fletchhq/fletch/examples/taskflow/app/policy"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/router"
)

// Health is the input of GET /healthz. Anyone may call it.
type Health struct{ fletch.Public }

// Bind implements router.Input: there is nothing to bind.
func (*Health) Bind(*fletch.Ctx) error { return nil }

// HealthDTO is the answer of GET /healthz.
type HealthDTO struct {
	Status string `json:"status"`
}

func routes(d Deps, authn *policy.Authenticator) func(*router.Router) {
	return func(r *router.Router) {
		r.Use(auth.SessionMiddleware(authn))

		router.GetJSON(r, "healthz", "/healthz", func(c *fletch.Ctx, _ *Health) (HealthDTO, error) {
			if err := d.DB.PingContext(c.Context()); err != nil {
				return HealthDTO{}, err
			}
			return HealthDTO{Status: "ok"}, nil
		})

		api.API{PubSub: d.PubSub, Now: d.Now}.Routes(r.Group("/api/v1"))

		liveOpts := append([]live.Option{
			live.WithSecret(d.Secret),
			live.WithLayout(layout),
			live.WithSessionBinding(func(req *http.Request) string {
				u, _ := auth.User(req.Context())
				return u
			}),
		}, d.Live...)
		fletch.MountLive(r.Group("/boards", pages.BoardGate), "board", "/{id}",
			pages.NewTaskBoard(d.PubSub, d.Now), liveOpts...)

		if d.DevLogin {
			r.Handle(http.MethodGet, "/dev/login/{id}", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
				if err != nil {
					http.NotFound(w, req)
					return
				}
				if _, err := data.FindUser(req.Context(), d.DB, id); err != nil {
					http.NotFound(w, req)
					return
				}
				if err := authn.Login(w, req, id); err != nil {
					http.Error(w, "login failed", http.StatusInternalServerError)
					return
				}
				http.Redirect(w, req, "/boards/1", http.StatusSeeOther)
			}), router.WithName("dev.login"))
		}
	}
}
