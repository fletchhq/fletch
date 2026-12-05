// Package openai is the OpenAI driver for package ai, written on net/http.
// New speaks the Responses API; Compatible speaks Chat Completions to any
// OpenAI-compatible server (Ollama, vLLM, LM Studio, Groq, xAI, DeepSeek,
// Mistral, OpenRouter, Together); Azure speaks the Azure OpenAI v1
// Responses API.
//
//	c := openai.New(os.Getenv("OPENAI_API_KEY"))
//	res, err := ai.GenerateText(ctx, c.Model("gpt-5.4"), ai.User("Hi"))
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"strings"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/internal/wire"
)

// DefaultBaseURL is the OpenAI API.
const DefaultBaseURL = "https://api.openai.com/v1"

type api int

const (
	apiResponses api = iota
	apiChat
)

// Client is an OpenAI API client. It is safe for concurrent use.
type Client struct {
	key          string
	baseURL      string
	http         *http.Client
	header       http.Header
	api          api
	name         string
	azure        bool
	nativeSearch bool
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the HTTP client. Default http.DefaultClient.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.http = hc } }

// WithBaseURL sets the API base URL, such as a proxy.
func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = strings.TrimSuffix(u, "/") } }

// WithHeader adds a header to every request.
func WithHeader(k, v string) Option { return func(c *Client) { c.header.Add(k, v) } }

// WithOrganization sets the OpenAI-Organization header.
func WithOrganization(id string) Option { return WithHeader("OpenAI-Organization", id) }

// WithProject sets the OpenAI-Project header.
func WithProject(id string) Option { return WithHeader("OpenAI-Project", id) }

// WithName sets the name models report as Provider, which keys
// Request.Provider and failover. Defaults: "openai" for New,
// "openai-compatible" for Compatible, "azure" for Azure.
func WithName(name string) Option { return func(c *Client) { c.name = name } }

// WithChatCompletions makes the client speak Chat Completions instead of
// the Responses API.
func WithChatCompletions() Option { return func(c *Client) { c.api = apiChat } }

// WithNativeToolSearch turns the Responses API's own tool search on or off
// for deferred tools. Default on; only gpt-5.4 and later support it, so
// turn it off for older models to get the emulated search_tools tool.
func WithNativeToolSearch(on bool) Option { return func(c *Client) { c.nativeSearch = on } }

func newClient(key, base, name string, a api, opts []Option) *Client {
	c := &Client{key: key, baseURL: base, http: http.DefaultClient, header: http.Header{}, api: a, name: name, nativeSearch: a == apiResponses}
	for _, o := range opts {
		o(c)
	}
	if c.api == apiChat {
		c.nativeSearch = false
	}
	return c
}

// New returns a client for the OpenAI Responses API.
func New(key string, opts ...Option) *Client {
	return newClient(key, DefaultBaseURL, "openai", apiResponses, opts)
}

// Compatible returns a Chat Completions client for an OpenAI-compatible
// server at baseURL, such as "http://localhost:11434/v1" for Ollama. key
// may be empty.
func Compatible(baseURL, key string, opts ...Option) *Client {
	return newClient(key, strings.TrimSuffix(baseURL, "/"), "openai-compatible", apiChat, opts)
}

// Azure returns the model of an Azure OpenAI deployment, through the v1
// Responses API at endpoint (https://<resource>.openai.azure.com).
func Azure(endpoint, deployment, key string, opts ...Option) *Model {
	c := newClient("", strings.TrimSuffix(endpoint, "/")+"/openai/v1", "azure", apiResponses, opts)
	c.azure = true
	c.key = key
	return c.Model(deployment)
}

func (c *Client) headers() http.Header {
	h := c.header.Clone()
	if c.key != "" {
		if c.azure {
			h.Set("api-key", c.key)
		} else {
			h.Set("Authorization", "Bearer "+c.key)
		}
	}
	return h
}

func (c *Client) post(ctx context.Context, path, model string, body any) (*http.Response, error) {
	return wire.Post(ctx, c.http, c.baseURL+path, c.headers(), body, func(status int, h http.Header, b []byte) error {
		return wire.StatusError(c.name, model, status, h, b)
	})
}

// Model returns the model id.
func (c *Client) Model(id string) *Model { return &Model{c: c, id: id} }

// Model is one OpenAI model. It implements ai.Model.
type Model struct {
	c  *Client
	id string
}

// Provider returns the client's provider name.
func (m *Model) Provider() string { return m.c.name }

// ID returns the model ID.
func (m *Model) ID() string { return m.id }

// NativeToolSearch reports whether deferred tools use the Responses API's
// tool_search.
func (m *Model) NativeToolSearch() bool { return m.c.nativeSearch }

// Generate sends one request.
func (m *Model) Generate(ctx context.Context, req *ai.Request) (*ai.Response, error) {
	if m.c.api == apiChat {
		return m.chatGenerate(ctx, req)
	}
	return m.responsesGenerate(ctx, req)
}

// Stream sends one streaming request.
func (m *Model) Stream(ctx context.Context, req *ai.Request) iter.Seq2[ai.Event, error] {
	if m.c.api == apiChat {
		return m.chatStream(ctx, req)
	}
	return m.responsesStream(ctx, req)
}

// hosted is a tool OpenAI runs itself.
type hosted struct {
	name string
	spec map[string]any
}

func (h *hosted) Name() string                 { return h.name }
func (h *hosted) Description() string          { return "OpenAI hosted " + h.name }
func (h *hosted) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (h *hosted) HostedBy() string             { return "openai" }
func (h *hosted) Call(context.Context, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("openai: hosted tools run at OpenAI")
}

// WebSearch is OpenAI's hosted web search tool.
func WebSearch() ai.HostedTool {
	return &hosted{name: "web_search", spec: map[string]any{"type": "web_search"}}
}

// FileSearch is OpenAI's hosted file search over vector stores.
func FileSearch(storeIDs ...string) ai.HostedTool {
	return &hosted{name: "file_search", spec: map[string]any{"type": "file_search", "vector_store_ids": storeIDs}}
}

func dataURL(mime string, data []byte) string {
	return "data:" + mime + ";base64," + b64(data)
}
