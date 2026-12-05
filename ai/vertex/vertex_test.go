package vertex_test

import (
	"context"
	"net/http"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/oauth2"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/vertex"
)

// authCheck records the Authorization and API key headers of each request
// before the cassette replays it.
type authCheck struct {
	mu   sync.Mutex
	auth []string
	key  []string
	next http.RoundTripper
}

func (a *authCheck) RoundTrip(r *http.Request) (*http.Response, error) {
	a.mu.Lock()
	a.auth = append(a.auth, r.Header.Get("Authorization"))
	a.key = append(a.key, r.Header.Get("X-Goog-Api-Key"))
	a.mu.Unlock()
	return a.next.RoundTrip(r)
}

func client(t *testing.T, scenario string) (*vertex.Client, *authCheck) {
	t.Helper()
	cas := aitest.NewCassette(t, filepath.Join("testdata", "cassettes", scenario+".json"))
	check := &authCheck{next: cas}
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "ya29.test", TokenType: "Bearer"})
	c, err := vertex.NewWithTokenSource("test-project", "us-central1", ts, vertex.WithTransport(check))
	if err != nil {
		t.Fatal(err)
	}
	return c, check
}

func TestContract(t *testing.T) {
	aitest.ModelContract(t, func(t *testing.T, scenario string) ai.Model {
		t.Helper()
		c, _ := client(t, scenario)
		id := "gemini-2.5-flash"
		if scenario == aitest.ScenarioInvalidRequest {
			id = "gemini-nope"
		}
		return c.Model(id)
	})
}

func TestAuthenticatesWithOAuth(t *testing.T) {
	c, check := client(t, aitest.ScenarioText)
	if _, err := ai.GenerateText(context.Background(), c.Model("gemini-2.5-flash"), ai.User(aitest.PromptText), ai.WithMaxTokens(64)); err != nil {
		t.Fatal(err)
	}
	if len(check.auth) != 1 || check.auth[0] != "Bearer ya29.test" || check.key[0] != "" {
		t.Errorf("auth = %v, api key = %v", check.auth, check.key)
	}
}

func TestBaseURLAndValidation(t *testing.T) {
	if got := vertex.BaseURL("p 1", "europe-west4"); got != "https://europe-west4-aiplatform.googleapis.com/v1/projects/p%201/locations/europe-west4/publishers/google" {
		t.Errorf("regional = %s", got)
	}
	if got := vertex.BaseURL("p", "global"); got != "https://aiplatform.googleapis.com/v1/projects/p/locations/global/publishers/google" {
		t.Errorf("global = %s", got)
	}
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "x"})
	if _, err := vertex.NewWithTokenSource("", "us-central1", ts); err == nil {
		t.Error("empty project accepted")
	}
	if _, err := vertex.NewWithTokenSource("p", "us-central1", nil); err == nil {
		t.Error("nil token source accepted")
	}
}
