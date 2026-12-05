// Package fletchapp is the Fletch entry of the TechEmpower Framework
// Benchmarks: the seven official workloads on a fletch.App with typed
// routes, Nock queries, a Crest template, and the app's cache.
package fletchapp

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"strconv"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/bench/techempower/fletchapp/views"
	"github.com/fletchhq/fletch/bench/techempower/tfb"
	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/httpengine"
	"github.com/fletchhq/fletch/router"
)

// Store is where the app reads and writes World and Fortune rows.
type Store interface {
	World(ctx context.Context, id int32) (tfb.World, error)
	// WorldsByID reads one row per id, each with its own statement.
	WorldsByID(ctx context.Context, ids []int32) ([]tfb.World, error)
	// CachedWorlds reads every row of cached_world, the table behind
	// /cached-worlds.
	CachedWorlds(ctx context.Context) ([]tfb.World, error)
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

// New builds the app on store, served by httpengine (WithFastServer).
// opts come after the app's own, so a caller can add WithNock, replace the
// cache, or add server options with another WithFastServer.
func New(store Store, opts ...fletch.Option) *fletch.App {
	h := &handlers{store: store}
	base := []fletch.Option{
		fletch.WithoutQueueWorker(),
		fletch.WithAllowMemoryQueue(),
		fletch.WithoutHealthChecks(),
		fletch.WithFastServer(httpengine.WithServerName(serverName)),
		fletch.WithRoutes(h.routes),
	}
	h.app = fletch.New(append(base, opts...)...)
	return h.app
}

// WarmCache stores every cached_world row in the app's cache, as the two int32
// fields of tfb.World. /cached-worlds decodes them and serializes the list
// on every request, as the spec asks.
func WarmCache(ctx context.Context, app *fletch.App, store Store) error {
	ws, err := store.CachedWorlds(ctx)
	if err != nil {
		return err
	}
	if len(ws) != tfb.WorldRows {
		return fmt.Errorf("fletchapp: %d cached_world rows, want %d", len(ws), tfb.WorldRows)
	}
	for _, w := range ws {
		if err := app.Cache().Set(ctx, cacheKey(w.ID), encodeWorld(w), 0); err != nil {
			return err
		}
	}
	return nil
}

var cacheKeys = func() []string {
	keys := make([]string, tfb.WorldRows+1)
	for id := 1; id <= tfb.WorldRows; id++ {
		keys[id] = "world:" + strconv.Itoa(id)
	}
	return keys
}()

func cacheKey(id int32) string { return cacheKeys[id] }

func encodeWorld(w tfb.World) []byte {
	b := binary.LittleEndian.AppendUint32(make([]byte, 0, 8), uint32(w.ID))
	return binary.LittleEndian.AppendUint32(b, uint32(w.RandomNumber))
}

func decodeWorld(b []byte) (tfb.World, bool) {
	if len(b) != 8 {
		return tfb.World{}, false
	}
	return tfb.World{
		ID:           int32(binary.LittleEndian.Uint32(b)),
		RandomNumber: int32(binary.LittleEndian.Uint32(b[4:])),
	}, true
}

const serverName = "Fletch"

func serverHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", serverName)
		next.ServeHTTP(w, r)
	})
}

// routes adds serverHeader with UseFastBypass: on the fast path httpengine
// writes the same header itself (WithServerName), so the routes stay on it.
// /plaintext and /json never block, so they are Inline and run on
// httpengine's event loops; the database routes stay off them.
func (h *handlers) routes(r *router.Router) {
	r.UseFastBypass(serverHeader)
	inline := r.Inline()
	router.GetText(inline, "plaintext", "/plaintext", h.plaintext)
	router.GetJSON(inline, "json", "/json", h.json)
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

func (h *handlers) queries(c *router.Ctx, in *QueriesInput) (tfb.Worlds, error) {
	ids := make([]int32, tfb.Count(in.Queries))
	for i := range ids {
		ids[i] = tfb.RandomID()
	}
	return h.store.WorldsByID(c.Context(), ids)
}

func (h *handlers) updates(c *router.Ctx, in *QueriesInput) (tfb.Worlds, error) {
	ws, err := h.store.WorldsByID(c.Context(), tfb.DistinctIDs(tfb.Count(in.Queries)))
	if err != nil {
		return nil, err
	}
	tfb.NewRandomNumbers(ws)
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

func (h *handlers) cachedWorlds(c *router.Ctx, in *CountInput) (tfb.Worlds, error) {
	ws := make(tfb.Worlds, tfb.Count(in.Count))
	ctx, store := c.Context(), h.app.Cache()
	var buf [8]byte
	for i := range ws {
		b, ok, err := cache.AppendGet(ctx, store, buf[:0], cacheKey(tfb.RandomID()))
		if err != nil {
			return nil, err
		}
		if ws[i], ok = decodeWorld(b); !ok {
			return nil, fmt.Errorf("fletchapp: world missing from the cache")
		}
	}
	return ws, nil
}
