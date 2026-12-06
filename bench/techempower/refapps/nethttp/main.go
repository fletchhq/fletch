// Command nethttp is the net/http + pgx/v5 + html/template reference server.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"

	"fletch.page/bench/techempower/internal/serve"
	"fletch.page/bench/techempower/refapps/pgstore"
	"fletch.page/bench/techempower/refapps/stdhandlers"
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
	h := &stdhandlers.Handlers{Store: store, Server: "net/http"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /plaintext", h.Plaintext)
	mux.HandleFunc("GET /json", h.JSON)
	mux.HandleFunc("GET /db", h.DB)
	mux.HandleFunc("GET /queries", h.Queries)
	mux.HandleFunc("GET /updates", h.Updates)
	mux.HandleFunc("GET /fortunes", h.Fortunes)
	mux.HandleFunc("GET /cached-worlds", h.CachedWorlds)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
