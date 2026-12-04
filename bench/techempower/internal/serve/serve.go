// Package serve holds the process setup every server binary of the suite
// shares, so each one runs with the same pool size and profiling hooks.
package serve

import (
	"log"
	"net/http"
	"net/http/pprof"
	"os"
	"strconv"
)

// PoolSize is the Postgres pool size of every server: $TFB_POOL, or 64.
func PoolSize() int32 {
	if n, err := strconv.Atoi(os.Getenv("TFB_POOL")); err == nil && n > 0 {
		return int32(n)
	}
	return 64
}

// Pprof serves net/http/pprof on addr, on its own listener so profiling
// never shares a mux or a port with the server under test. An empty addr
// does nothing.
func Pprof(addr string) {
	if addr == "" {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	go func() { log.Println(http.ListenAndServe(addr, mux)) }()
}
