// Command standalone-live mounts a Live view on a plain http.ServeMux.
package main

import (
	"log"
	"net/http"

	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
)

func newMux(opts ...live.Option) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/{$}", live.New(func() live.Component { return &Counter{} }, opts...))
	mux.Handle(client.Path(), client.Handler())
	return mux
}

func main() {
	log.Fatal(http.ListenAndServe(":8080", newMux()))
}
