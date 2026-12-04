package main

import (
	"net/http"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"
)

func main() {
	app := fletch.New(fletch.WithAlpine(), fletch.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/", http.NotFoundHandler())
	}))
	http.ListenAndServe(":0", app.Handler())
}
