package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func refreshClient(t *testing.T, h http.HandlerFunc, mutate func(*Config)) *Client {
	t.Helper()

	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	now := time.Unix(1_800_000_000, 0)
	cfg := Config{
		Preset:       Preset{Name: "fake", Endpoint: Endpoint{AuthURL: srv.URL + "/a", TokenURL: srv.URL + "/token"}, Profile: oidcProfile},
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  "http://localhost/cb",
		Now:          func() time.Time { return now },
	}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRefreshSuccessAndRotation(t *testing.T) {
	var form url.Values
	c := refreshClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-2", "refresh_token": "rt-2", "expires_in": 600, "token_type": "Bearer", "scope": "a b"})
	}, nil)
	tok, err := c.Refresh(context.Background(), "rt-1")
	if err != nil {
		t.Fatal(err)
	}
	if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "rt-1" || form.Get("client_id") != clientID || form.Get("client_secret") != clientSecret {
		t.Fatalf("request form: %v", form)
	}
	if tok.AccessToken != "at-2" || tok.RefreshToken != "rt-2" || tok.Scope != "a b" || !tok.Expiry.Equal(time.Unix(1_800_000_600, 0)) {
		t.Fatalf("token: %+v", tok)
	}
}

func TestRefreshKeepsRefreshTokenWhenNotRotated(t *testing.T) {
	c := refreshClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-2", "expires_in": 60})
	}, nil)
	tok, err := c.Refresh(context.Background(), "rt-1")
	if err != nil || tok.RefreshToken != "rt-1" {
		t.Fatalf("token: %+v err: %v", tok, err)
	}
}

func TestRefreshErrors(t *testing.T) {
	calls := 0
	c := refreshClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant", "error_description": "revoked rt-1"})
	}, nil)
	_, err := c.Refresh(context.Background(), "rt-1")
	if !errors.Is(err, ErrRefresh) || errors.Is(err, ErrExchange) {
		t.Fatalf("err = %v", err)
	}
	if got := err.Error(); !strings.Contains(got, "invalid_grant") || strings.Contains(got, "rt-1") || strings.Contains(got, clientSecret) {
		t.Fatalf("error text: %q", got)
	}

	calls = 0
	if tok, err := c.Refresh(context.Background(), ""); !errors.Is(err, ErrRefresh) || tok != nil || calls != 0 {
		t.Fatalf("empty token: %v %v calls=%d", tok, err, calls)
	}

	ok200 := refreshClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"foo":1}`)) }, nil)
	if _, err := ok200.Refresh(context.Background(), "x"); !errors.Is(err, ErrRefresh) {
		t.Fatalf("no access token: %v", err)
	}
	garbage := refreshClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`<html>`)) }, nil)
	if _, err := garbage.Refresh(context.Background(), "x"); !errors.Is(err, ErrRefresh) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestRefreshUsesBasicAuthAndDynamicSecret(t *testing.T) {
	var user, pass string
	var form url.Values
	n := 0
	c := refreshClient(t, func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ = r.BasicAuth()
		_ = r.ParseForm()
		form = r.PostForm
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at"})
	}, func(cfg *Config) {
		cfg.Endpoint.BasicAuth = true
		cfg.ClientSecret = "static"
		cfg.ClientSecretFunc = func(context.Context) (string, error) { n++; return "dynamic-secret", nil }
	})
	if _, err := c.Refresh(context.Background(), "rt"); err != nil {
		t.Fatal(err)
	}
	if user != clientID || pass != "dynamic-secret" || n != 1 || form.Get("client_secret") != "" {
		t.Fatalf("basic %q:%q calls=%d form=%v", user, pass, n, form)
	}

	bad := refreshClient(t, func(http.ResponseWriter, *http.Request) { t.Error("token endpoint reached") }, func(cfg *Config) {
		cfg.ClientSecretFunc = func(context.Context) (string, error) { return "", errors.New("key unavailable") }
	})
	if _, err := bad.Refresh(context.Background(), "rt"); !errors.Is(err, ErrRefresh) {
		t.Fatalf("secret func error: %v", err)
	}
}
