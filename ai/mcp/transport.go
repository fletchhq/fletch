package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

func newConfig(opts []ClientOption) clientConfig {
	cfg := clientConfig{name: "fletch-mcp", version: "0", protocol: LatestProtocol, httpClient: http.DefaultClient}
	for _, o := range opts {
		o(&cfg)
	}
	return cfg
}

// HTTPError is a Streamable HTTP response that is not a JSON-RPC message,
// such as a 401 with its Bearer challenge.
type HTTPError struct {
	StatusCode int
	// WWWAuthenticate is the challenge of a 401 or 403.
	WWWAuthenticate string
	Body            string
}

func (e *HTTPError) Error() string {
	msg := fmt.Sprintf("mcp: HTTP %d", e.StatusCode)
	if b := strings.TrimSpace(e.Body); b != "" {
		msg += ": " + b
	}
	return msg
}

// Dial connects to a Streamable HTTP endpoint such as
// "https://api.example.com/mcp".
func Dial(ctx context.Context, url string, opts ...ClientOption) (*Client, error) {
	cfg := newConfig(opts)
	t := &httpTransport{url: url, hc: cfg.httpClient, bearer: cfg.bearer}
	return newClient(ctx, t, opts)
}

type httpTransport struct {
	url    string
	hc     *http.Client
	bearer func(ctx context.Context) (string, error)

	mu      sync.Mutex
	session string
}

func (t *httpTransport) post(ctx context.Context, method string, body []byte, h sendHeaders) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, t.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	if h.protocol != "" {
		req.Header.Set(headerProtocol, h.protocol)
	}
	if h.method != "" {
		req.Header.Set(headerMethod, h.method)
	}
	if h.name != "" && headerSafe(h.name) {
		req.Header.Set(headerName, h.name)
	}
	t.mu.Lock()
	if t.session != "" {
		req.Header.Set(headerSession, t.session)
	}
	t.mu.Unlock()
	if t.bearer != nil {
		tok, err := t.bearer(ctx)
		if err != nil {
			return nil, fmt.Errorf("mcp: bearer token: %w", err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	return t.hc.Do(req)
}

// headerSafe reports whether v can travel as a header value unencoded.
func headerSafe(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

func (t *httpTransport) send(ctx context.Context, m *message, h sendHeaders) (*message, error) {
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	resp, err := t.post(ctx, http.MethodPost, body, h)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if m.Method == "initialize" {
		if id := resp.Header.Get(headerSession); id != "" {
			t.mu.Lock()
			t.session = id
			t.mu.Unlock()
		}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var em message
		if json.Unmarshal(b, &em) == nil && em.Error != nil {
			return nil, em.Error
		}
		return nil, &HTTPError{StatusCode: resp.StatusCode, WWWAuthenticate: resp.Header.Get("WWW-Authenticate"), Body: string(b)}
	}
	if !m.isRequest() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, nil
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mt == "text/event-stream" {
		return readSSE(resp.Body, m.ID)
	}
	var out message
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxLine)).Decode(&out); err != nil {
		return nil, fmt.Errorf("mcp: decode response: %w", err)
	}
	return &out, nil
}

// readSSE reads events until the response to id.
func readSSE(r io.Reader, id json.RawMessage) (*message, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	var data []string
	for {
		more := sc.Scan()
		line := strings.TrimRight(sc.Text(), "\r")
		if !more || line == "" {
			if len(data) > 0 {
				var m message
				if json.Unmarshal([]byte(strings.Join(data, "\n")), &m) == nil && m.Method == "" && bytes.Equal(m.ID, id) {
					return &m, nil
				}
				data = data[:0]
			}
			if !more {
				if err := sc.Err(); err != nil {
					return nil, err
				}
				return nil, errors.New("mcp: event stream ended before the response")
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(v, " "))
		}
	}
}

func (t *httpTransport) close() error {
	t.mu.Lock()
	session := t.session
	t.session = ""
	t.mu.Unlock()
	if session == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set(headerSession, session)
	if t.bearer != nil {
		if tok, err := t.bearer(ctx); err == nil && tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := t.hc.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Connect speaks newline-delimited JSON-RPC over r and w, such as the pipes
// of a process or an in-memory pair. Close closes w when it is an
// io.Closer.
func Connect(ctx context.Context, r io.Reader, w io.Writer, opts ...ClientOption) (*Client, error) {
	closeFn := func() error { return nil }
	if c, ok := w.(io.Closer); ok {
		closeFn = c.Close
	}
	return newClient(ctx, newStreamTransport(r, w, closeFn), opts)
}

// Exec starts cmd and speaks stdio to it. Close closes its stdin and waits
// for it to exit, killing it after five seconds.
func Exec(ctx context.Context, cmd *exec.Cmd, opts ...ClientOption) (*Client, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var st *streamTransport
	st = newStreamTransport(stdout, stdin, func() error {
		_ = stdin.Close()
		select {
		case <-st.done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-st.done
		}
		_ = cmd.Wait()
		return nil
	})
	return newClient(ctx, st, opts)
}

type streamTransport struct {
	wmu sync.Mutex
	w   io.Writer

	mu      sync.Mutex
	pending map[string]chan *message
	err     error
	done    chan struct{}

	closeOnce sync.Once
	closeFn   func() error
}

func newStreamTransport(r io.Reader, w io.Writer, closeFn func() error) *streamTransport {
	t := &streamTransport{w: w, pending: map[string]chan *message{}, done: make(chan struct{}), closeFn: closeFn}
	go t.readLoop(r)
	return t
}

func (t *streamTransport) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		var m message
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method == "" && len(m.ID) > 0:
			t.mu.Lock()
			ch := t.pending[string(m.ID)]
			delete(t.pending, string(m.ID))
			t.mu.Unlock()
			if ch != nil {
				ch <- &m
			}
		case m.isRequest():
			// The client offers no capabilities, so it answers a server's
			// ping and refuses anything else.
			resp := &response{JSONRPC: "2.0", ID: m.ID, Result: map[string]any{}}
			if m.Method != "ping" {
				resp = errorResponse(m.ID, CodeMethodNotFound, "method not found: "+m.Method)
			}
			b, _ := json.Marshal(resp)
			_ = t.write(b)
		}
	}
	t.mu.Lock()
	t.err = sc.Err()
	if t.err == nil {
		t.err = io.EOF
	}
	t.mu.Unlock()
	close(t.done)
}

func (t *streamTransport) write(b []byte) error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	_, err := t.w.Write(append(b, '\n'))
	return err
}

func (t *streamTransport) send(ctx context.Context, m *message, _ sendHeaders) (*message, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var ch chan *message
	if m.isRequest() {
		ch = make(chan *message, 1)
		t.mu.Lock()
		t.pending[string(m.ID)] = ch
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			delete(t.pending, string(m.ID))
			t.mu.Unlock()
		}()
	}
	if err := t.write(b); err != nil {
		return nil, fmt.Errorf("mcp: write: %w", err)
	}
	if ch == nil {
		return nil, nil
	}
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.done:
		select {
		case resp := <-ch:
			return resp, nil
		default:
		}
		t.mu.Lock()
		err := t.err
		t.mu.Unlock()
		return nil, fmt.Errorf("mcp: connection closed: %w", err)
	}
}

func (t *streamTransport) close() error {
	var err error
	t.closeOnce.Do(func() { err = t.closeFn() })
	return err
}
