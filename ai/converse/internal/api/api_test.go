package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/ai/converse/internal/api"
)

func TestCallRateLimits(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		hdr    map[string]string
		body   string
		want   time.Duration
	}{
		"retry-after":      {429, map[string]string{"Retry-After": "7"}, "", 7 * time.Second},
		"telegram body":    {429, nil, `{"ok":false,"parameters":{"retry_after":12}}`, 12 * time.Second},
		"no hint":          {429, nil, "", api.DefaultRetryAfter},
		"github remaining": {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)}, "", time.Hour},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for k, v := range c.hdr {
				w.Header().Set(k, v)
			}
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		err := api.Call(context.Background(), srv.Client(), "x", "POST", srv.URL, nil, map[string]any{}, nil)
		srv.Close()
		var rl *converse.RateLimitError
		if !errors.As(err, &rl) || rl.RetryAfter > c.want || rl.RetryAfter < c.want-2*time.Second {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCallErrorsAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/forbidden":
			w.WriteHeader(403)
		case "/ok":
			_, _ = w.Write([]byte(`{"n":3}`))
		default:
			_, _ = w.Write([]byte("0123456789"))
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	var se *api.StatusError
	if err := api.Call(ctx, srv.Client(), "x", "GET", srv.URL+"/forbidden", nil, nil, nil); !errors.As(err, &se) || se.Status != 403 {
		t.Errorf("403: %v", err)
	}
	var out struct{ N int }
	if err := api.Call(ctx, srv.Client(), "x", "GET", srv.URL+"/ok", nil, nil, &out); err != nil || out.N != 3 {
		t.Errorf("ok: %v %+v", err, out)
	}
	if _, _, err := api.Get(ctx, srv.Client(), "x", srv.URL+"/file", nil, 5); !errors.Is(err, api.ErrTooLarge) {
		t.Errorf("cap: %v", err)
	}
	if b, mime, err := api.Get(ctx, srv.Client(), "x", srv.URL+"/file", nil, 10); err != nil || string(b) != "0123456789" || mime == "" {
		t.Errorf("get: %q %q %v", b, mime, err)
	}
}
