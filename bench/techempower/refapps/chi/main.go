// Command chi is the go-chi/chi/v5 + pgx/v5 + html/template reference server.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"

	"github.com/fletchhq/fletch/bench/techempower/internal/serve"
	"github.com/fletchhq/fletch/bench/techempower/refapps/pgstore"
	"github.com/fletchhq/fletch/bench/techempower/refapps/stdhandlers"
	"github.com/go-chi/chi/v5"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	pprofAddr := flag.String("pprof", "", "serve net/http/pprof on this address")
	flag.Parse()
	serve.Pprof(*pprofAddr)
	store, err := pgstore.Open(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	h := &stdhandlers.Handlers{Store: store, Server: "chi"}
	r := chi.NewRouter()
	r.Get("/plaintext", h.Plaintext)
	r.Get("/json", h.JSON)
	r.Get("/db", h.DB)
	r.Get("/queries", h.Queries)
	r.Get("/updates", h.Updates)
	r.Get("/fortunes", h.Fortunes)
	r.Get("/cached-worlds", h.CachedWorlds)
	log.Fatal(http.ListenAndServe(*addr, r))
}
