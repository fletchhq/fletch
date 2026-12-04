package fletch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/router"
)

type optsIn struct{ router.Public }

func (*optsIn) Bind(*router.Ctx) error { return nil }

type pageFunc func(ctx context.Context, w io.Writer) error

func (f pageFunc) Render(ctx context.Context, w io.Writer) error { return f(ctx, w) }

var errTeapot = errors.New("teapot")

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func optsApp(opts ...Option) *App {
	return New(append(opts, WithRoutes(func(r *router.Router) {
		router.GetJSON(r, "boom", "/boom", func(*router.Ctx, *optsIn) (string, error) {
			return "", errors.New("db down")
		})
		router.GetJSON(r, "missing", "/missing", func(*router.Ctx, *optsIn) (string, error) {
			return "", &router.StatusError{Status: http.StatusNotFound, Message: "no such thing"}
		})
		router.GetJSON(r, "tea", "/tea", func(*router.Ctx, *optsIn) (string, error) {
			return "", errTeapot
		})
		router.GetPage(r, "page", "/page", func(*router.Ctx, *optsIn) (*router.PageResult, error) {
			return nil, errors.New("page down")
		})
		router.GetHTML(r, "html", "/html", func(*router.Ctx, *optsIn) (router.Renderer, error) {
			return pageFunc(func(context.Context, io.Writer) error { return errors.New("render failed") }), nil
		})
	}))...)
}

func TestDefaultReporterLogsTypedRoute5xx(t *testing.T) {
	buf := captureLogs(t)
	app := optsApp()
	for _, path := range []string{"/boom", "/page", "/html"} {
		buf.Reset()
		rec := get(app, path, "X-Request-ID", "req-123")
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s: status = %d", path, rec.Code)
		}
		out := buf.String()
		for _, want := range []string{"level=ERROR", "method=GET", "path=" + path, "status=500", "request_id=req-123"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: log missing %q: %s", path, want, out)
			}
		}
	}
}

func TestDefaultReporterIgnores4xx(t *testing.T) {
	buf := captureLogs(t)
	app := optsApp()
	if rec := get(app, "/missing"); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
	if buf.Len() != 0 {
		t.Fatalf("4xx was logged: %s", buf.String())
	}
}

func TestWithRouterOptionsMapError(t *testing.T) {
	buf := captureLogs(t)
	app := optsApp(WithRouterOptions(router.MapError(errTeapot, http.StatusTeapot)))
	if rec := get(app, "/tea"); rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d", rec.Code)
	}
	if buf.Len() != 0 {
		t.Fatalf("4xx was logged: %s", buf.String())
	}
	app = optsApp(WithRouterOptions(router.MapError(errTeapot, http.StatusServiceUnavailable)))
	if rec := get(app, "/tea"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(buf.String(), "status=503") {
		t.Fatalf("mapped 5xx not logged with its status: %s", buf.String())
	}
}

func TestWithRouterOptionsAppendsInOrder(t *testing.T) {
	app := optsApp(
		WithRouterOptions(router.WithErrorMapper(func(err error) int {
			if errors.Is(err, errTeapot) {
				return http.StatusConflict
			}
			return 0
		})),
		WithRouterOptions(router.MapError(errTeapot, http.StatusTeapot)),
	)
	if rec := get(app, "/tea"); rec.Code != http.StatusConflict {
		t.Fatalf("first mapper should win, status = %d", rec.Code)
	}
}

func TestWithRouterOptionsErrorPage(t *testing.T) {
	app := optsApp(WithRouterOptions(router.WithErrorPage(func(r *http.Request, status int, err error) router.Renderer {
		return pageFunc(func(_ context.Context, w io.Writer) error {
			_, e := io.WriteString(w, "<h1>oops "+http.StatusText(status)+"</h1>")
			return e
		})
	})))
	rec := get(app, "/page")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "<h1>oops Internal Server Error</h1>") {
		t.Fatalf("status = %d body = %q", rec.Code, rec.Body.String())
	}
}

func TestWithRouterOptionsReporterOverridesDefault(t *testing.T) {
	buf := captureLogs(t)
	var mu sync.Mutex
	var got []error
	var status int
	app := optsApp(WithRouterOptions(router.WithErrorReporter(func(ctx context.Context, err error) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, err)
		status = router.ReportedStatus(ctx)
	})))
	get(app, "/boom")
	get(app, "/missing")
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].Error() != "db down" || status != 500 {
		t.Fatalf("reported %v status %d", got, status)
	}
	if buf.Len() != 0 {
		t.Fatalf("default reporter still ran: %s", buf.String())
	}
}
