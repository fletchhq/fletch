// Package fletchapp is the Fletch entry of the TechEmpower Framework
// Benchmarks: the seven official workloads on a fletch.App with typed
// routes, Nock queries, a Crest template, and the app's cache.
package fletchapp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/bench/techempower/fletchapp/views"
	"github.com/fletchhq/fletch/bench/techempower/tfb"
	"github.com/fletchhq/fletch/router"
)

// Store is where the app reads and writes World and Fortune rows.
type Store interface {
	World(ctx context.Context, id int32) (tfb.World, error)
	Worlds(ctx context.Context) ([]tfb.World, error)
	Fortunes(ctx context.Context) ([]tfb.Fortune, error)
	UpdateWorlds(ctx context.Context, ws []tfb.World) error
}

// NoInput is the input of the routes without parameters.
type NoInput struct{ router.Public }

// QueriesInput is the input of /queries and /updates.
type QueriesInput struct {
	router.Public
	Queries string `query:"queries"`
}

// CountInput is the input of /cached-worlds.
type CountInput struct {
	router.Public
	Count string `query:"count"`
}

type handlers struct {
	store Store
	app   *fletch.App
}

// New builds the app on store. opts come after the app's own, so a caller
// can add WithNock or replace the cache.
func New(store Store, opts ...fletch.Option) *fletch.App {
	h := &handlers{store: store}
	base := []fletch.Option{
		fletch.WithoutQueueWorker(),
		fletch.WithAllowMemoryQueue(),
		fletch.WithoutHealthChecks(),
		fletch.WithRoutes(h.routes),
	}
	h.app = fletch.New(append(base, opts...)...)
	return h.app
}

// WarmCache stores every World row in the app's cache as its JSON.
func WarmCache(ctx context.Context, app *fletch.App, store Store) error {
	ws, err := store.Worlds(ctx)
	if err != nil {
		return err
	}
	if len(ws) != tfb.WorldRows {
		return fmt.Errorf("fletchapp: %d world rows, want %d", len(ws), tfb.WorldRows)
	}
	for _, w := range ws {
		b, err := json.Marshal(w)
		if err != nil {
			return err
		}
		if err := app.Cache().Set(ctx, cacheKey(w.ID), b, 0); err != nil {
			return err
		}
	}
	return nil
}

func cacheKey(id int32) string { return "world:" + strconv.Itoa(int(id)) }

func serverHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "Fletch")
		next.ServeHTTP(w, r)
	})
}

func (h *handlers) routes(r *router.Router) {
	r.Use(serverHeader)
	router.GetText(r, "plaintext", "/plaintext", h.plaintext)
	router.GetJSON(r, "json", "/json", h.json)
	router.GetJSON(r, "db", "/db", h.db)
	router.GetJSON(r, "queries", "/queries", h.queries)
	router.GetJSON(r, "updates", "/updates", h.updates)
	router.GetHTML(r, "fortunes", "/fortunes", h.fortunes)
	router.GetJSON(r, "cached-worlds", "/cached-worlds", h.cachedWorlds)
}

func (h *handlers) plaintext(*router.Ctx, *NoInput) (string, error) { return tfb.HelloWorld, nil }

func (h *handlers) json(*router.Ctx, *NoInput) (tfb.Message, error) {
	return tfb.Message{Message: tfb.HelloWorld}, nil
}

func (h *handlers) db(c *router.Ctx, _ *NoInput) (tfb.World, error) {
	return h.store.World(c.Context(), tfb.RandomID())
}

func (h *handlers) queries(c *router.Ctx, in *QueriesInput) ([]tfb.World, error) {
	n := tfb.Count(in.Queries)
	ws := make([]tfb.World, n)
	for i := range ws {
		w, err := h.store.World(c.Context(), tfb.RandomID())
		if err != nil {
			return nil, err
		}
		ws[i] = w
	}
	return ws, nil
}

func (h *handlers) updates(c *router.Ctx, in *QueriesInput) ([]tfb.World, error) {
	ids := tfb.DistinctIDs(tfb.Count(in.Queries))
	ws := make([]tfb.World, len(ids))
	for i, id := range ids {
		w, err := h.store.World(c.Context(), id)
		if err != nil {
			return nil, err
		}
		w.RandomNumber = tfb.RandomID()
		ws[i] = w
	}
	if err := h.store.UpdateWorlds(c.Context(), ws); err != nil {
		return nil, err
	}
	return ws, nil
}

func (h *handlers) fortunes(c *router.Ctx, _ *NoInput) (router.Renderer, error) {
	fs, err := h.store.Fortunes(c.Context())
	if err != nil {
		return nil, err
	}
	fs = append(fs, tfb.Fortune{ID: 0, Message: tfb.AdditionalFortune})
	tfb.SortFortunes(fs)
	return views.Fortunes{Rows: fs}, nil
}

func (h *handlers) cachedWorlds(c *router.Ctx, in *CountInput) (json.RawMessage, error) {
	n := tfb.Count(in.Count)
	var b bytes.Buffer
	b.Grow(n * 32)
	b.WriteByte('[')
	for i := range n {
		v, ok, err := h.app.Cache().Get(c.Context(), cacheKey(tfb.RandomID()))
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("fletchapp: world missing from the cache")
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(v)
	}
	b.WriteByte(']')
	return b.Bytes(), nil
}
