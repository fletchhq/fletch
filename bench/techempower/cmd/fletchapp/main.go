// Command fletchapp serves the Fletch TFB app on -addr against the Postgres
// database at $TFB_DSN. With -prefork N on Linux it serves with N worker
// processes, each with its own share of the pool and its own cache.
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
	inline := flag.Bool("inline", false, "run every handler on the event loops, not only the inline routes")
	prefork := flag.Int("prefork", 0, "serve with this many processes of GOMAXPROCS=1 sharing the port (Linux)")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	worker, err := httpengine.Prefork(ctx, *prefork)
	if err != nil {
		log.Fatal(err)
	}
	if !worker {
		return
	}
	pool := serve.PoolSize()
	if id := os.Getenv(httpengine.PreforkWorkerEnv); id != "" {
		pool = max(1, pool/int32(*prefork))
		if id != "1" {
			*pprofAddr = ""
		}
	}
	serve.Pprof(*pprofAddr)

	db, err := postgres.Open(ctx, os.Getenv("TFB_DSN"), postgres.WithMaxConns(pool), postgres.WithMinConns(pool))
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
