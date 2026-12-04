// Package stdhandlers are the net/http handlers of the nethttp and chi
// reference servers, so the two differ only in their router.
package stdhandlers

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"strconv"

	"github.com/fletchhq/fletch/bench/techempower/refapps/pgstore"
	"github.com/fletchhq/fletch/bench/techempower/tfb"
)

// Handlers serve the seven workloads from a store.
type Handlers struct {
	Store  *pgstore.Store
	Server string
}

var helloWorld = []byte(tfb.HelloWorld)

func (h *Handlers) head(w http.ResponseWriter, contentType string, n int) {
	hd := w.Header()
	hd["Server"] = []string{h.Server}
	hd["Content-Type"] = []string{contentType}
	hd["Content-Length"] = []string{strconv.Itoa(n)}
}

func (h *Handlers) writeJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.head(w, "application/json", len(b))
	w.Write(b)
}

func (h *Handlers) fail(w http.ResponseWriter, err error) {
	log.Println(err)
	w.Header()["Server"] = []string{h.Server}
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// Plaintext serves /plaintext.
func (h *Handlers) Plaintext(w http.ResponseWriter, _ *http.Request) {
	h.head(w, "text/plain", len(helloWorld))
	w.Write(helloWorld)
}

// JSON serves /json.
func (h *Handlers) JSON(w http.ResponseWriter, _ *http.Request) {
	h.writeJSON(w, tfb.Message{Message: tfb.HelloWorld})
}

// DB serves /db.
func (h *Handlers) DB(w http.ResponseWriter, r *http.Request) {
	world, err := h.Store.World(r.Context(), tfb.RandomID())
	if err != nil {
		h.fail(w, err)
		return
	}
	h.writeJSON(w, world)
}

// Queries serves /queries.
func (h *Handlers) Queries(w http.ResponseWriter, r *http.Request) {
	ws, err := h.Store.Queries(r.Context(), tfb.Count(r.URL.Query().Get("queries")))
	if err != nil {
		h.fail(w, err)
		return
	}
	h.writeJSON(w, ws)
}

// Updates serves /updates.
func (h *Handlers) Updates(w http.ResponseWriter, r *http.Request) {
	ws, err := h.Store.Updates(r.Context(), tfb.Count(r.URL.Query().Get("queries")))
	if err != nil {
		h.fail(w, err)
		return
	}
	h.writeJSON(w, ws)
}

// Fortunes serves /fortunes.
func (h *Handlers) Fortunes(w http.ResponseWriter, r *http.Request) {
	fs, err := h.Store.SortedFortunes(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	var b bytes.Buffer
	if err := pgstore.FortunesTemplate.Execute(&b, fs); err != nil {
		h.fail(w, err)
		return
	}
	h.head(w, "text/html; charset=utf-8", b.Len())
	w.Write(b.Bytes())
}

// CachedWorlds serves /cached-worlds.
func (h *Handlers) CachedWorlds(w http.ResponseWriter, r *http.Request) {
	h.writeJSON(w, h.Store.CachedWorlds(tfb.Count(r.URL.Query().Get("count"))))
}
