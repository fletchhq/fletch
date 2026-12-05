package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestPresetsPassNewValidation(t *testing.T) {
	presets := map[string]Preset{
		"apple": Apple(), "discord": Discord(), "microsoft": Microsoft(""), "slack": Slack(), "x": X(), "twitter": Twitter(),
		"linkedin": LinkedIn(), "gitlab": GitLab(""), "facebook": Facebook(), "google": Google(), "github": GitHub(),
	}
	for want, p := range presets {
		if want == "twitter" {
			want = "x"
		}
		if p.Name != want {
			t.Errorf("%s: name %q", want, p.Name)
		}
		if _, err := New(Config{Preset: p, ClientID: "c", ClientSecret: "s", RedirectURL: "https://app.example/cb"}); err != nil {
			t.Errorf("%s: %v", want, err)
		}
	}
	if !X().Endpoint.BasicAuth {
		t.Error("X needs Basic token auth")
	}
	if got := Apple().Endpoint.AuthParams.Get("response_mode"); got != "form_post" {
		t.Errorf("apple response_mode %q", got)
	}
}

func TestMicrosoftTenant(t *testing.T) {
	cases := map[string]string{
		"":                                     "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
		"organizations":                        "https://login.microsoftonline.com/organizations/oauth2/v2.0/authorize",
		"consumers":                            "https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize",
		"72f988bf-86f1-41af-91ab-2d7cd011db47": "https://login.microsoftonline.com/72f988bf-86f1-41af-91ab-2d7cd011db47/oauth2/v2.0/authorize",
		"../evil?x=#":                          "https://login.microsoftonline.com/..%2Fevil%3Fx=%23/oauth2/v2.0/authorize",
	}
	for tenant, want := range cases {
		if got := Microsoft(tenant).Endpoint.AuthURL; got != want {
			t.Errorf("tenant %q: %s, want %s", tenant, got, want)
		}
	}
	if got := Microsoft("t").Endpoint.TokenURL; got != "https://login.microsoftonline.com/t/oauth2/v2.0/token" {
		t.Errorf("token url %s", got)
	}
}

func TestGitLabBaseURL(t *testing.T) {
	p := GitLab("https://git.example.com/")
	if p.Endpoint.AuthURL != "https://git.example.com/oauth/authorize" || p.Endpoint.UserInfoURL != "https://git.example.com/oauth/userinfo" {
		t.Fatalf("%+v", p.Endpoint)
	}
	if GitLab("").Endpoint.TokenURL != "https://gitlab.com/oauth/token" {
		t.Fatal("default base")
	}
	if _, err := New(Config{Preset: GitLab("http://git.example.com"), ClientID: "c", RedirectURL: "https://a.example/cb"}); err == nil {
		t.Fatal("plain-http self-hosted GitLab accepted")
	}
}

func profileFrom(t *testing.T, p Preset, body any, status int) (Profile, string, error) {
	t.Helper()

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	ep := p.Endpoint
	ep.UserInfoURL = srv.URL + "/me"
	pr, err := p.Profile(context.Background(), srv.Client(), ep, Token{AccessToken: "tok"})
	return pr, gotAuth, err
}

func TestProviderProfiles(t *testing.T) {
	type tc struct {
		name   string
		preset Preset
		body   any
		want   Profile
	}
	cases := []tc{
		{"discord", Discord(), map[string]any{"id": "80351110224678912", "username": "nelly", "global_name": "Nelly", "avatar": "8342729096ea3675442027381ff50dfe", "email": "n@example.com", "verified": true},
			Profile{Subject: "80351110224678912", Name: "Nelly", Email: "n@example.com", EmailVerified: true, Picture: "https://cdn.discordapp.com/avatars/80351110224678912/8342729096ea3675442027381ff50dfe.png"}},
		{"discord unverified", Discord(), map[string]any{"id": "1", "username": "u", "email": "n@example.com", "verified": false},
			Profile{Subject: "1", Name: "u", Email: "n@example.com"}},
		{"microsoft mail", Microsoft(""), map[string]any{"id": "oid-1", "displayName": "Ada", "mail": "ada@contoso.com", "userPrincipalName": "ada@contoso.onmicrosoft.com"},
			Profile{Subject: "oid-1", Name: "Ada", Email: "ada@contoso.com"}},
		{"microsoft upn", Microsoft(""), map[string]any{"id": "oid-1", "displayName": "Ada", "userPrincipalName": "ada@contoso.onmicrosoft.com"},
			Profile{Subject: "oid-1", Name: "Ada", Email: "ada@contoso.onmicrosoft.com"}},
		{"slack", Slack(), map[string]any{"ok": true, "sub": "U123", "email": "s@example.com", "email_verified": true, "name": "Sam", "picture": "http://p"},
			Profile{Subject: "U123", Name: "Sam", Email: "s@example.com", EmailVerified: true, Picture: "http://p"}},
		{"x", X(), map[string]any{"data": map[string]any{"id": "2244994945", "name": "X Dev", "username": "xdev", "profile_image_url": "http://img"}},
			Profile{Subject: "2244994945", Name: "X Dev", Picture: "http://img"}},
		{"linkedin", LinkedIn(), map[string]any{"sub": "782bbtaQ", "name": "Ada L", "email": "a@example.com", "email_verified": true, "picture": "http://p"},
			Profile{Subject: "782bbtaQ", Name: "Ada L", Email: "a@example.com", EmailVerified: true, Picture: "http://p"}},
		{"gitlab", GitLab(""), map[string]any{"sub": "42", "name": "Git Lab", "email": "g@example.com", "email_verified": true},
			Profile{Subject: "42", Name: "Git Lab", Email: "g@example.com", EmailVerified: true}},
		{"facebook", Facebook(), map[string]any{"id": "10159", "name": "Fay", "email": "f@example.com", "picture": map[string]any{"data": map[string]any{"url": "http://fb/p.jpg"}}},
			Profile{Subject: "10159", Name: "Fay", Email: "f@example.com", Picture: "http://fb/p.jpg"}},
	}
	for _, c := range cases {
		got, auth, err := profileFrom(t, c.preset, c.body, 200)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		got.Raw = nil
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
		if auth != "Bearer tok" {
			t.Errorf("%s: authorization %q", c.name, auth)
		}
	}
}

func TestProviderProfileFailures(t *testing.T) {
	if _, _, err := profileFrom(t, Slack(), map[string]any{"ok": false, "error": "invalid_auth"}, 200); err == nil || !strings.Contains(err.Error(), "invalid_auth") {
		t.Errorf("slack ok:false: %v", err)
	}
	for name, p := range map[string]Preset{"discord": Discord(), "microsoft": Microsoft(""), "x": X(), "facebook": Facebook(), "linkedin": LinkedIn()} {
		if _, _, err := profileFrom(t, p, map[string]any{"error": "no"}, 401); err == nil {
			t.Errorf("%s: 401 accepted", name)
		}
	}
	c, _ := New(Config{Preset: Discord(), ClientID: "c", RedirectURL: "https://a.example/cb"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"username":"x"}`)) }))
	defer srv.Close()
	c.cfg.Endpoint.UserInfoURL = srv.URL
	c.client = srv.Client()
	if _, err := c.FetchProfile(context.Background(), Token{AccessToken: "t"}); err == nil {
		t.Error("profile without subject accepted")
	}
}
