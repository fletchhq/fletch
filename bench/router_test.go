package bench

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fletchhq/fletch/router"
)

const matchPattern = "/tasks/{id}/comments/{cid}"

func matchRouter() *router.Router {
	r := router.New()
	r.Handle("GET", "/", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r.Handle("GET", "/tasks", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r.Handle("GET", "/tasks/{id}", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r.Handle("GET", matchPattern, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r.Handle("GET", "/boards/{id}/tasks", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r.Handle("POST", "/tasks", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	return r
}

func BenchmarkRouterMatch(b *testing.B) {
	r := matchRouter()
	req := httptest.NewRequest("GET", "/tasks/42/comments/7", nil)
	w := newNopWriter()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.ServeHTTP(w, req)
	}
}

type taskIn struct {
	router.Public
	ID  string
	CID string
}

func (in *taskIn) Bind(c *router.Ctx) error {
	in.ID, in.CID = c.Param("id"), c.Param("cid")
	return nil
}

type comment struct {
	ID   string `json:"id"`
	CID  string `json:"cid"`
	Body string `json:"body"`
	Done bool   `json:"done"`
}

func BenchmarkTypedJSONRoute(b *testing.B) {
	r := router.New()
	router.GetJSON(r, "comment", matchPattern, func(_ *router.Ctx, in *taskIn) (comment, error) {
		return comment{ID: in.ID, CID: in.CID, Body: "Looks good", Done: true}, nil
	})
	req := httptest.NewRequest("GET", "/tasks/42/comments/7", nil)
	w := newNopWriter()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.ServeHTTP(w, req)
	}
}

func BenchmarkNetHTTPJSON(b *testing.B) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+matchPattern, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(comment{ID: r.PathValue("id"), CID: r.PathValue("cid"), Body: "Looks good", Done: true})
	})
	req := httptest.NewRequest("GET", "/tasks/42/comments/7", nil)
	w := newNopWriter()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		mux.ServeHTTP(w, req)
	}
}
