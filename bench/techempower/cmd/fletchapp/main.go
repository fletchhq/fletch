// Command fletchapp serves the Fletch TFB app on -addr against the Postgres
// database at $TFB_DSN.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/bench/techempower/fletchapp"
	"github.com/fletchhq/fletch/bench/techempower/internal/serve"
	"github.com/fletchhq/fletch/httpengine"
	"github.com/fletchhq/fletch/nock/postgres"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	pprofAddr := flag.String("pprof", "", "serve net/http/pprof on this address")
	reactor := flag.Bool("reactor", true, "serve fast-path requests on epoll/kqueue event loops")
	inline := flag.Bool("inline", false, "run handlers on the event loops instead of a goroutine per busy connection")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serve.Pprof(*pprofAddr)

	db, err := postgres.Open(ctx, os.Getenv("TFB_DSN"), postgres.WithMaxConns(serve.PoolSize()), postgres.WithMinConns(serve.PoolSize()))
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	store := fletchapp.NockStore{DB: db}
	app := fletchapp.New(store, fletch.WithNock(db),
		fletch.WithFastServer(httpengine.WithReactor(*reactor), httpengine.WithInlineDispatch(*inline)))
	if err := fletchapp.WarmCache(ctx, app, store); err != nil {
		log.Fatal(err)
	}
	if err := app.ListenAndServe(ctx, *addr); err != nil {
		log.Fatal(err)
	}
}
