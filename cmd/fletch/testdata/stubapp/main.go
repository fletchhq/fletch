// Command stubapp stands in for an app under fletch dev in tests. It
// serves its STUB_VERSION and exits cleanly on an interrupt.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"time"
)

func main() {
	ver := os.Getenv("STUB_VERSION")
	fmt.Println("stub", ver, "starting")
	if os.Getenv("STUB_FAIL") == "1" {
		fmt.Println("stub", ver, "crashing")
		os.Exit(3)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<html><body><p>v=%s</p></body></html>", ver)
	})
	mux.HandleFunc("GET /assets/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "stub %s asset %s", ver, r.URL.Path)
	})
	mux.HandleFunc("GET /live-fail", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Fletch-Live-Error", "mount")
		http.Error(w, "PathValue(id) is empty", http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		fmt.Fprintf(w, "v=%s", ver)
	})
	mux.HandleFunc("GET /slow-image", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(make([]byte, 1024))
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		w.Write(make([]byte, 1024))
	})
	mux.HandleFunc("GET /loading", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><body><p>v=%s</p><img src="/hanging-image"></body></html>`, ver)
	})
	mux.HandleFunc("GET /hanging-image", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	})
	mux.HandleFunc("POST /_fletch/ax/query", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"columns":["n"],"rows":[[1]],"read_only":true}`)
	})
	mux.HandleFunc("POST /_fletch/ax/schema", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"live":true,"dialect":"sqlite","tables":[{"name":"stub","columns":[],"indexes":[]}]}`)
	})
	mux.HandleFunc("POST /_fletch/ax/db_connections", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"role":"primary","driver":"sqlite","dsn":"stub.db","pool":{"max_open":0,"open":1,"in_use":1,"idle":0,"wait_count":0,"wait_duration_ms":0}}]`)
	})
	mux.HandleFunc("POST /_fletch/ax/jobs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><body>catch-all page</body></html>")
	})
	if addr := os.Getenv("FLETCH_DASHBOARD_ADDR"); addr != "" {
		dash := http.NewServeMux()
		dash.HandleFunc("GET /api/overview", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"app":"stub","version":%q,"host":%q,"proxy":%q}`, ver, r.Host, os.Getenv("FLETCH_DEV_PROXY"))
		})
		go http.ListenAndServe(addr, dash)
	}
	mux.HandleFunc("GET /env", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "dashboard=%q no_dashboard=%q", os.Getenv("FLETCH_DASHBOARD_ADDR"), os.Getenv("FLETCH_NO_DASHBOARD"))
	})
	srv := &http.Server{Addr: os.Getenv("FLETCH_ADDR"), Handler: mux}
	done := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt)
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		close(done)
	}()
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		fmt.Println("stub", ver, err)
		os.Exit(1)
	}
	<-done
	fmt.Println("stub", ver, "stopped")
}
