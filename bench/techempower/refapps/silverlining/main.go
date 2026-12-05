// Command silverlining is the go-www/silverlining + pgx/v5 + html/template
// reference server. With -prefork it runs one single-threaded process per
// CPU on a shared port.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"log"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/fletchhq/fletch/bench/techempower/internal/serve"
	"github.com/fletchhq/fletch/bench/techempower/refapps/pgstore"
	"github.com/fletchhq/fletch/bench/techempower/tfb"
	"github.com/go-www/silverlining"
)

type app struct{ store *pgstore.Store }

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	pprofAddr := flag.String("pprof", "", "serve net/http/pprof on this address")
	prefork := flag.Bool("prefork", false, "run one process per CPU")
	flag.Parse()

	child := *prefork && silverlining.PreforkIsChild()
	if !child {
		serve.Pprof(*pprofAddr)
	}
	if *prefork {
		// The pool size is per process; keep the total at $TFB_POOL.
		pool := max(1, int(serve.PoolSize())/runtime.NumCPU())
		os.Setenv("TFB_POOL", strconv.Itoa(pool))
	}
	if child {
		exitWithParent()
	}

	store, err := pgstore.Open(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	a := &app{store: store}
	if *prefork {
		log.Fatal(silverlining.ListenAndServePrefork(*addr, a.serve))
	}
	log.Fatal(silverlining.ListenAndServe(*addr, a.serve))
}

// exitWithParent ends a prefork child once the parent is gone, so killing
// the parent never leaves workers holding the port.
func exitWithParent() {
	ppid := os.Getppid()
	go func() {
		for range time.Tick(100 * time.Millisecond) {
			if os.Getppid() != ppid {
				os.Exit(0)
			}
		}
	}()
}

func (a *app) serve(r *silverlining.Context) {
	if r.Method() != silverlining.MethodGET {
		fail(r, 405, "method not allowed", nil)
		return
	}
	ctx := context.Background()
	switch string(r.Path()) {
	case "/plaintext":
		r.ResponseHeaders().Set("Content-Type", "text/plain")
		_ = r.WriteFullBodyString(200, tfb.HelloWorld)
	case "/json":
		writeJSON(r, tfb.Message{Message: tfb.HelloWorld})
	case "/db":
		w, err := a.store.World(ctx, tfb.RandomID())
		reply(r, w, err)
	case "/queries":
		ws, err := a.store.Queries(ctx, tfb.Count(param(r, "queries")))
		reply(r, ws, err)
	case "/updates":
		ws, err := a.store.Updates(ctx, tfb.Count(param(r, "queries")))
		reply(r, ws, err)
	case "/fortunes":
		fs, err := a.store.SortedFortunes(ctx)
		if err != nil {
			fail(r, 500, "internal server error", err)
			return
		}
		var buf bytes.Buffer
		if err := pgstore.FortunesTemplate.Execute(&buf, fs); err != nil {
			fail(r, 500, "internal server error", err)
			return
		}
		r.ResponseHeaders().Set("Content-Type", "text/html; charset=utf-8")
		_ = r.WriteFullBody(200, buf.Bytes())
	case "/cached-worlds":
		writeJSON(r, a.store.CachedWorlds(tfb.Count(param(r, "count"))))
	default:
		fail(r, 404, "not found", nil)
	}
}

func param(r *silverlining.Context, name string) string {
	v, _ := r.GetQueryParamString(name)
	return v
}

func reply(r *silverlining.Context, v any, err error) {
	if err != nil {
		fail(r, 500, "internal server error", err)
		return
	}
	writeJSON(r, v)
}

func writeJSON(r *silverlining.Context, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fail(r, 500, "internal server error", err)
		return
	}
	r.ResponseHeaders().Set("Content-Type", "application/json")
	_ = r.WriteFullBody(200, b)
}

func fail(r *silverlining.Context, status int, msg string, err error) {
	if err != nil {
		log.Println(err)
	}
	r.ResponseHeaders().Set("Content-Type", "text/plain; charset=utf-8")
	_ = r.WriteFullBodyString(status, msg)
}
