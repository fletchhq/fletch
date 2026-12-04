package fletch

import (
	"context"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
	"time"

	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/router"
)

func TestDefaultMiddlewareContextValues(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var app *App
	var gotApp *App
	var gotDB any
	var id, method string
	app = New(WithDB(db.DB), WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/v", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			gotApp, gotDB, id = AppFrom(ctx), DB(ctx), RequestIDFrom(ctx)
			method, _ = requestLine(ctx)
		}))
	}))
	rec := get(app, "/v")
	if gotApp != app || gotDB != any(db.DB) || method != http.MethodGet {
		t.Fatalf("app %p db %p method %q", gotApp, gotDB, method)
	}
	if !regexp.MustCompile(`^[A-Z2-7]{26}$`).MatchString(id) || rec.Header().Get(RequestIDHeader) != id {
		t.Fatalf("id %q, header %q", id, rec.Header().Get(RequestIDHeader))
	}
}

func TestRequestCtxCancelsLazily(t *testing.T) {
	parent, stop := context.WithCancel(context.WithValue(context.Background(), ctxTestKey{}, "parent"))
	defer stop()
	rc := &requestCtx{parent: parent, static: context.WithValue(context.Background(), ctxTestKey{}, "static")}
	if rc.Value(ctxTestKey{}) != "static" {
		t.Fatal("static values must shadow the parent's")
	}
	if rc.child.Load() != nil || rc.Err() != nil {
		t.Fatal("cancelable before anyone asked")
	}
	before := runtime.NumGoroutine()
	child, cancelChild := context.WithCancel(rc)
	defer cancelChild()
	if n := runtime.NumGoroutine(); n > before {
		t.Fatalf("WithCancel on the request context started %d goroutines", n-before)
	}
	rc.cancel()
	select {
	case <-child.Done():
	case <-time.After(time.Second):
		t.Fatal("child not canceled with the request")
	}
	if parent.Err() != nil {
		t.Fatal("canceling the request canceled its parent")
	}

	rc2 := &requestCtx{parent: parent, static: context.Background()}
	done := rc2.Done()
	stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("parent cancellation did not reach the request")
	}
}

type ctxTestKey struct{}

func TestStreamCanceledAtShutdownOnly(t *testing.T) {
	streaming := make(chan struct{})
	ended := make(chan struct{})
	var plainCtx context.Context
	app := New(WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/events", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			close(streaming)
			<-r.Context().Done()
			close(ended)
		}))
		r.Handle(http.MethodGet, "/plain", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			plainCtx = r.Context()
			w.Write([]byte("ok"))
		}))
	}))
	get(app, "/plain")
	if rc, ok := plainCtx.(*requestCtx); !ok || rc.child.Load() != nil {
		t.Fatalf("plain request context %T made cancelable", plainCtx)
	}
	go get(app, "/events")
	<-streaming
	app.streams.cancelAll()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("stream not canceled")
	}
}
