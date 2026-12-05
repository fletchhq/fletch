package aitest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Recording reports whether AI_RECORD=1 is set: cassettes then call the
// real API and save what they see, instead of replaying.
func Recording() bool { return os.Getenv("AI_RECORD") == "1" }

// Interaction is one recorded HTTP exchange. Request headers are never
// saved, so API keys never reach a cassette; the "key" query parameter is
// dropped too.
type Interaction struct {
	Method string `json:"method"`
	// Path is the URL path and query, without the host.
	Path string `json:"path"`
	// Request is the request body, when it is JSON.
	Request json.RawMessage   `json:"request,omitempty"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	// Body is the response body as text; a stream is its raw SSE.
	Body string `json:"body"`
}

// Cassette is an http.RoundTripper that replays interactions from a JSON
// file in order, or with AI_RECORD=1 records them from the network and
// writes the file when the test ends.
type Cassette struct {
	t      testing.TB
	path   string
	record bool
	real   http.RoundTripper

	mu    sync.Mutex
	items []Interaction
	pos   int
	sent  []json.RawMessage
}

// NewCassette opens the cassette at path (conventionally
// testdata/cassettes/<name>.json). In replay mode a missing file fails t.
func NewCassette(t testing.TB, path string) *Cassette {
	t.Helper()
	c := &Cassette{t: t, path: path, record: Recording(), real: http.DefaultTransport}
	if c.record {
		t.Cleanup(c.save)
		return c
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("aitest: cassette %s: %v (record it with AI_RECORD=1)", path, err)
	}
	if err := json.Unmarshal(b, &c.items); err != nil {
		t.Fatalf("aitest: cassette %s: %v", path, err)
	}
	t.Cleanup(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.pos < len(c.items) && !t.Failed() {
			t.Errorf("aitest: cassette %s: %d of %d interactions were not used", path, len(c.items)-c.pos, len(c.items))
		}
	})
	return c
}

// Client returns an HTTP client that uses the cassette.
func (c *Cassette) Client() *http.Client { return &http.Client{Transport: c} }

// Requests returns the JSON bodies sent so far, so a test can check what a
// driver put on the wire.
func (c *Cassette) Requests() []json.RawMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]json.RawMessage(nil), c.sent...)
}

func cleanPath(u *url.URL) string {
	q := u.Query()
	q.Del("key")
	p := u.EscapedPath()
	if e := q.Encode(); e != "" {
		p += "?" + e
	}
	return p
}

// RoundTrip replays or records one exchange.
func (c *Cassette) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	var reqJSON json.RawMessage
	if json.Valid(body) {
		reqJSON = append(json.RawMessage(nil), body...)
	}
	c.mu.Lock()
	c.sent = append(c.sent, reqJSON)
	c.mu.Unlock()
	path := cleanPath(req.URL)
	if c.record {
		return c.recordOne(req, path, reqJSON)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pos >= len(c.items) {
		return nil, fmt.Errorf("aitest: cassette %s has no interaction left for %s %s", c.path, req.Method, path)
	}
	it := c.items[c.pos]
	if it.Method != req.Method || it.Path != path {
		return nil, fmt.Errorf("aitest: cassette %s interaction %d is %s %s, got %s %s", c.path, c.pos, it.Method, it.Path, req.Method, path)
	}
	c.pos++
	h := http.Header{}
	for k, v := range it.Headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: it.Status, Status: fmt.Sprintf("%d %s", it.Status, http.StatusText(it.Status)),
		Header: h, Body: io.NopCloser(strings.NewReader(it.Body)), Request: req,
		ProtoMajor: 1, ProtoMinor: 1, ContentLength: int64(len(it.Body)),
	}, nil
}

var keptHeaders = []string{"Content-Type", "Retry-After", "Retry-After-Ms", "Request-Id", "X-Request-Id"}

func (c *Cassette) recordOne(req *http.Request, path string, reqJSON json.RawMessage) (*http.Response, error) {
	res, err := c.real.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		return nil, err
	}
	res.Body = io.NopCloser(bytes.NewReader(b))
	it := Interaction{Method: req.Method, Path: path, Request: reqJSON, Status: res.StatusCode, Body: string(b), Headers: map[string]string{}}
	for _, k := range keptHeaders {
		if v := res.Header.Get(k); v != "" {
			it.Headers[k] = v
		}
	}
	c.mu.Lock()
	c.items = append(c.items, it)
	c.mu.Unlock()
	return res, nil
}

func (c *Cassette) save() {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, err := json.MarshalIndent(c.items, "", "  ")
	if err != nil {
		c.t.Errorf("aitest: cassette %s: %v", c.path, err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		c.t.Errorf("aitest: cassette %s: %v", c.path, err)
		return
	}
	if err := os.WriteFile(c.path, append(b, '\n'), 0o644); err != nil {
		c.t.Errorf("aitest: cassette %s: %v", c.path, err)
	}
}
