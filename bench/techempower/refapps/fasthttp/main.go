// Command fasthttp is the valyala/fasthttp + pgx/v5 + html/template
// reference server.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"

	"github.com/fletchhq/fletch/bench/techempower/internal/serve"
	"github.com/fletchhq/fletch/bench/techempower/refapps/pgstore"
	"github.com/fletchhq/fletch/bench/techempower/tfb"
	"github.com/valyala/fasthttp"
)

type app struct{ store *pgstore.Store }

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	pprofAddr := flag.String("pprof", "", "serve net/http/pprof on this address")
	flag.Parse()
	serve.Pprof(*pprofAddr)
	store, err := pgstore.Open(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	a := &app{store: store}
	s := &fasthttp.Server{Handler: a.serve, Name: "fasthttp"}
	log.Fatal(s.ListenAndServe(*addr))
}

func (a *app) serve(ctx *fasthttp.RequestCtx) {
	if !ctx.IsGet() {
		ctx.Error("method not allowed", fasthttp.StatusMethodNotAllowed)
		return
	}
	switch string(ctx.Path()) {
	case "/plaintext":
		ctx.SetContentType("text/plain")
		ctx.WriteString(tfb.HelloWorld)
	case "/json":
		writeJSON(ctx, tfb.Message{Message: tfb.HelloWorld})
	case "/db":
		w, err := a.store.World(ctx, tfb.RandomID())
		reply(ctx, w, err)
	case "/queries":
		ws, err := a.store.Queries(ctx, tfb.Count(string(ctx.QueryArgs().Peek("queries"))))
		reply(ctx, ws, err)
	case "/updates":
		ws, err := a.store.Updates(ctx, tfb.Count(string(ctx.QueryArgs().Peek("queries"))))
		reply(ctx, ws, err)
	case "/fortunes":
		fs, err := a.store.SortedFortunes(ctx)
		if err != nil {
			fail(ctx, err)
			return
		}
		ctx.SetContentType("text/html; charset=utf-8")
		if err := pgstore.FortunesTemplate.Execute(ctx, fs); err != nil {
			fail(ctx, err)
		}
	case "/cached-worlds":
		writeJSON(ctx, a.store.CachedWorlds(tfb.Count(string(ctx.QueryArgs().Peek("count")))))
	default:
		ctx.NotFound()
	}
}

func reply(ctx *fasthttp.RequestCtx, v any, err error) {
	if err != nil {
		fail(ctx, err)
		return
	}
	writeJSON(ctx, v)
}

func writeJSON(ctx *fasthttp.RequestCtx, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fail(ctx, err)
		return
	}
	ctx.SetContentType("application/json")
	ctx.Write(b)
}

func fail(ctx *fasthttp.RequestCtx, err error) {
	log.Println(err)
	ctx.ResetBody()
	ctx.Error("internal server error", fasthttp.StatusInternalServerError)
}
