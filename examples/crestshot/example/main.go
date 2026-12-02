// Command example serves a page with a build-time <CodeShot>.
//
//	go build -tags crestbuild -o .crest/bin/compiler ./crest.plugins.go
//	.crest/bin/compiler compile --assets assets .
//	go run .
package main

import (
	"log"
	"net/http"

	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/crest/plugin"
)

func newMux(assetsDir string) *http.ServeMux {
	resolver := plugin.DirSink(assetsDir, "/assets")
	mux := http.NewServeMux()
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.Dir(assetsDir))))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		p := &Page{Title: "CodeShot"}
		if err := p.Render(crest.WithAssetResolver(r.Context(), resolver), w); err != nil {
			log.Println("render:", err)
		}
	})
	return mux
}

func main() {
	log.Fatal(http.ListenAndServe(":8080", newMux("assets")))
}
