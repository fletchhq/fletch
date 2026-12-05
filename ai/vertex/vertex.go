// Package vertex runs Gemini models on Google Cloud Vertex AI. It reuses
// the ai/gemini driver, which Vertex shares the wire format with, and
// authenticates with OAuth tokens from Application Default Credentials
// instead of an API key. Models keep the provider name "gemini", so
// gemini hosted tools and Request.Provider["gemini"] apply to them.
//
//	c, err := vertex.New(ctx, "my-project", "us-central1")
//	m := c.Model(modelID)
package vertex

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/fletchhq/fletch/ai/gemini"
)

// Scope is the OAuth scope Vertex AI needs.
const Scope = "https://www.googleapis.com/auth/cloud-platform"

// Client is a Vertex AI client for one project and location. It is safe
// for concurrent use.
type Client struct{ g *gemini.Client }

// Option configures a Client.
type Option func(*config)

type config struct {
	base    http.RoundTripper
	baseURL string
}

// WithTransport sets the transport under the OAuth one. Default
// http.DefaultTransport.
func WithTransport(rt http.RoundTripper) Option { return func(c *config) { c.base = rt } }

// WithBaseURL replaces the regional endpoint, such as a Private Service
// Connect address. The URL ends before /models.
func WithBaseURL(u string) Option { return func(c *config) { c.baseURL = u } }

// New returns a client that authenticates with Application Default
// Credentials: GOOGLE_APPLICATION_CREDENTIALS, gcloud's user credentials,
// or the metadata server of the workload.
func New(ctx context.Context, project, location string, opts ...Option) (*Client, error) {
	ts, err := google.DefaultTokenSource(ctx, Scope)
	if err != nil {
		return nil, err
	}
	return NewWithTokenSource(project, location, ts, opts...)
}

// NewWithTokenSource returns a client that authenticates with ts.
func NewWithTokenSource(project, location string, ts oauth2.TokenSource, opts ...Option) (*Client, error) {
	if project == "" || location == "" {
		return nil, errors.New("vertex: a project and a location are required")
	}
	if ts == nil {
		return nil, errors.New("vertex: a token source is required")
	}
	cfg := config{base: http.DefaultTransport, baseURL: BaseURL(project, location)}
	for _, o := range opts {
		o(&cfg)
	}
	hc := &http.Client{Transport: &oauth2.Transport{Source: oauth2.ReuseTokenSource(nil, ts), Base: cfg.base}}
	return &Client{g: gemini.New("", gemini.WithHTTPClient(hc), gemini.WithBaseURL(cfg.baseURL))}, nil
}

// BaseURL is the Vertex AI endpoint of Google's publisher models in
// project and location; the location "global" has no regional host.
func BaseURL(project, location string) string {
	host := location + "-aiplatform.googleapis.com"
	if location == "global" {
		host = "aiplatform.googleapis.com"
	}
	return "https://" + host + "/v1/projects/" + url.PathEscape(project) + "/locations/" + url.PathEscape(location) + "/publishers/google"
}

// Model returns the Gemini model id served by Vertex AI.
func (c *Client) Model(id string) *gemini.Model { return c.g.Model(id) }
