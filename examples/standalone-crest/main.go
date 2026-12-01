// Command standalone-crest serves a Crest component with only net/http.
package main

import (
	"log"
	"net/http"
	"strconv"
)

func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		label := r.URL.Query().Get("label")
		if label == "" {
			label = "Counter"
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		c := &Counter{Label: label, Count: n, Tags: []string{"crest", "net/http"}}
		if err := c.Render(r.Context(), w); err != nil {
			log.Println("render:", err)
		}
	})
	return mux
}

func main() {
	log.Fatal(http.ListenAndServe(":8080", newMux()))
}
