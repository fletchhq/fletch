package main

import (
	"net/http"

	"fletch.page"
	"fletch.page/router"
)

func main() {
	app := fletch.New(fletch.WithAlpine(), fletch.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/", http.NotFoundHandler())
	}))
	http.ListenAndServe(":0", app.Handler())
}
