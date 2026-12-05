package fletch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/fletchhq/fletch/httpengine"
	"github.com/fletchhq/fletch/router"
)

// TestFastServerTypedClientCancel: a typed route on the fast path that waits
// on its request context sees context.Canceled once the client goes away,
// over HTTP/1.1 on every driver and over h2c, as it does under net/http.
func TestFastServerTypedClientCancel(t *testing.T) {
	h2c := h2cClient()
	for _, tc := range []struct {
		name   string
		opts   []httpengine.Option
		client *http.Client
	}{
		{"h1-reactor", nil, &http.Client{Transport: &http.Transport{}}},
		{"h1-goroutine", []httpengine.Option{httpengine.WithReactor(false)}, &http.Client{Transport: &http.Transport{}}},
		{"h1-inline", []httpengine.Option{httpengine.WithInlineDispatch(true)}, &http.Client{Transport: &http.Transport{}}},
		{"h2c", nil, h2c},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{}, 1)
			got := make(chan error, 1)
			a := New(WithFastServer(tc.opts...), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
				router.GetText(r, "", "/wait", func(c *router.Ctx, _ *fastNoInput) (string, error) {
					started <- struct{}{}
					select {
					case <-c.Context().Done():
						got <- c.Context().Err()
					case <-time.After(5 * time.Second):
						got <- errors.New("no cancellation within 5s")
					}
					return "", nil
				})
			}))
			base, _, _ := serveFastApp(t, a, serveConfig{grace: time.Second})
			ctx, cancel := context.WithCancel(context.Background())
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/wait", nil)
			errc := make(chan error, 1)
			go func() {
				res, err := tc.client.Do(req)
				if err == nil {
					res.Body.Close()
				}
				errc <- err
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not start")
			}
			cancel()
			select {
			case err := <-got:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("handler context: %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("handler context not canceled within 2s of the client going away")
			}
			<-errc
		})
	}
}

// TestFastServerRequestTrailers: a net/http route behind WithFastServer
// reads request trailers after draining the body, over HTTP/1.1 and h2c.
func TestFastServerRequestTrailers(t *testing.T) {
	a := New(WithFastServer(), WithAllowMemoryQueue(), WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodPost, "/sum", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, string(b)+"|"+r.Trailer.Get("X-Checksum"))
		}))
	}))
	base, _, _ := serveFastApp(t, a, serveConfig{})
	h2c := h2cClient()
	for name, client := range map[string]*http.Client{"h1": {Transport: &http.Transport{}}, "h2c": h2c} {
		pr, pw := io.Pipe()
		req, _ := http.NewRequest(http.MethodPost, base+"/sum", pr)
		req.Trailer = http.Header{"X-Checksum": nil}
		go func() {
			_, _ = io.WriteString(pw, "payload")
			req.Trailer.Set("X-Checksum", "demo")
			pw.Close()
		}()
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if string(b) != "payload|demo" || (name == "h2c") != (res.ProtoMajor == 2) {
			t.Fatalf("%s: %s %q, want payload|demo", name, res.Proto, b)
		}
	}
}

func h2cClient() *http.Client {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	return &http.Client{Transport: &http.Transport{Protocols: &p}}
}
