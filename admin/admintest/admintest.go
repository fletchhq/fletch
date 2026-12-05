// Package admintest drives admin panels in tests: a header-based
// authenticator, a fixed subject table for switching roles, an HTTP client
// that handles CSRF, and a Live client for index and form events over the
// SSE+POST transport admin panels serve.
package admintest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/rbac"
)

// UserHeader carries the user ID that Auth authenticates.
const UserHeader = "X-Admintest-User"

type headerAuth struct{}

// Auth returns an authenticator that trusts UserHeader. Use it in tests
// only.
func Auth() auth.Authenticator { return headerAuth{} }

func (headerAuth) Authenticate(r *http.Request) (string, error) {
	if u := r.Header.Get(UserHeader); u != "" {
		return u, nil
	}
	return "", auth.ErrUnauthenticated
}

func (headerAuth) Describe() auth.Description { return auth.Description{Provider: "admintest"} }

// Subjects resolves user IDs through a fixed table, for admin.WithSubject.
// Unknown users get a subject with no roles.
func Subjects(m map[string]rbac.Subject) func(ctx context.Context, userID string) (rbac.Subject, error) {
	return func(_ context.Context, userID string) (rbac.Subject, error) {
		s, ok := m[userID]
		if !ok {
			return rbac.Subject{ID: userID}, nil
		}
		if s.ID == "" {
			s.ID = userID
		}
		return s, nil
	}
}

// Client is an HTTP client for one test server with a cookie jar.
type Client struct {
	tb   testing.TB
	srv  *httptest.Server
	hc   *http.Client
	user string
}

// New serves h for the length of the test.
func New(tb testing.TB, h http.Handler) *Client {
	tb.Helper()
	srv := httptest.NewServer(h)
	tb.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Client{tb: tb, srv: srv, hc: hc}
}

// URL is the server's base URL.
func (c *Client) URL() string { return c.srv.URL }

// As returns a client that sends requests as user, sharing the cookie jar.
func (c *Client) As(user string) *Client {
	cp := *c
	cp.user = user
	return &cp
}

// Response is a finished request.
type Response struct {
	Status int
	Header http.Header
	Body   string
}

func (c *Client) do(req *http.Request) *Response {
	c.tb.Helper()
	if c.user != "" {
		req.Header.Set(UserHeader, c.user)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		c.tb.Fatalf("admintest: %s %s: %v", req.Method, req.URL.Path, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return &Response{Status: res.StatusCode, Header: res.Header, Body: string(b)}
}

// Get requests path.
func (c *Client) Get(path string) *Response {
	c.tb.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.srv.URL+path, nil)
	return c.do(req)
}

// CSRFToken returns the token from the CSRF cookie the panel set for
// path, or "".
func (c *Client) CSRFToken(path string) string {
	u, _ := url.Parse(c.srv.URL + path)
	for _, ck := range c.hc.Jar.Cookies(u) {
		if ck.Name == "fletch_csrf" {
			if i := strings.LastIndexByte(ck.Value, '.'); i > 0 {
				return ck.Value[:i]
			}
		}
	}
	return ""
}

// Post submits form to path with the CSRF token, fetching a page first
// when the jar has no CSRF cookie yet.
func (c *Client) Post(path string, form url.Values) *Response {
	c.tb.Helper()
	if c.CSRFToken(path) == "" {
		c.Get(path)
	}
	f := url.Values{}
	for k, v := range form {
		f[k] = v
	}
	f.Set(auth.DefaultCSRFField, c.CSRFToken(path))
	return c.PostRaw(path, f)
}

// PostRaw submits form as is, without adding a CSRF token.
func (c *Client) PostRaw(path string, form url.Values) *Response {
	c.tb.Helper()
	req, _ := http.NewRequest(http.MethodPost, c.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.do(req)
}

var (
	sidRE  = regexp.MustCompile(`data-f-sid="([^"]*)"`)
	fpRE   = regexp.MustCompile(`data-f-fp="([^"]*)"`)
	csrfRE = regexp.MustCompile(`data-f-csrf="([^"]*)"`)
)

// Live is a Live page joined the way the browser runtime joins an admin
// panel: an SSE stream for the server's frames and a POST, carrying the
// page's CSRF token, for each event.
type Live struct {
	tb     testing.TB
	c      *Client
	path   string
	csrf   string
	stream string
	ref    int
	seen   int
	in     chan []byte
	// HTML is the dead render.
	HTML string
	// Frames holds every frame received, in order.
	Frames []string
}

// Frame is the server's answer to one event.
type Frame struct {
	Raw      string
	Err      map[string]string
	Redirect string
	Events   map[string]json.RawMessage
}

// Live opens the Live page at path and joins its session. It fails the
// test unless the page answers 200 with a Live root.
func (c *Client) Live(path string) *Live {
	c.tb.Helper()
	res := c.Get(path)
	sid, fp := sidRE.FindStringSubmatch(res.Body), fpRE.FindStringSubmatch(res.Body)
	if res.Status != http.StatusOK || sid == nil || fp == nil || sid[1] == "" {
		c.tb.Fatalf("admintest: GET %s is not a Live page: %d\n%s", path, res.Status, res.Body)
	}
	l := &Live{tb: c.tb, c: c, path: path, in: make(chan []byte, 64), HTML: res.Body}
	if m := csrfRE.FindStringSubmatch(res.Body); m != nil {
		l.csrf = html.UnescapeString(m[1])
	}
	join, _ := json.Marshal(map[string]any{"t": "join", "sid": sid[1], "fp": fp[1], "url": path})
	ctx, cancel := context.WithCancel(context.Background())
	c.tb.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.srv.URL+path, bytes.NewReader(join))
	req.Header.Set("Accept", "text/event-stream")
	l.headers(req)
	stream, err := c.hc.Do(req)
	if err != nil {
		c.tb.Fatalf("admintest: joining %s: %v", path, err)
	}
	if stream.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(stream.Body)
		stream.Body.Close()
		c.tb.Fatalf("admintest: joining %s: %d %s", path, stream.StatusCode, b)
	}
	go func() {
		defer close(l.in)
		defer stream.Body.Close()
		sc := bufio.NewScanner(stream.Body)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				l.in <- []byte(data)
			}
		}
	}()
	open := l.await(func(f map[string]json.RawMessage) bool { return string(f["t"]) == `"open"` })
	_ = json.Unmarshal(open["c"], &l.stream)
	l.await(func(f map[string]json.RawMessage) bool { return string(f["t"]) == `"mount"` })
	return l
}

func (l *Live) headers(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	if l.csrf != "" {
		req.Header.Set(auth.DefaultCSRFHeader, l.csrf)
	}
	if l.c.user != "" {
		req.Header.Set(UserHeader, l.c.user)
	}
}

// send POSTs an event frame. An error frame in the answer is delivered
// like a streamed one.
func (l *Live) send(v map[string]any) {
	l.tb.Helper()
	v["c"] = l.stream
	b, _ := json.Marshal(v)
	req, _ := http.NewRequest(http.MethodPost, l.c.srv.URL+l.path, bytes.NewReader(b))
	l.headers(req)
	res, err := l.c.hc.Do(req)
	if err != nil {
		l.tb.Fatalf("admintest: sending %s: %v", b, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode == http.StatusAccepted {
		return
	}
	var f map[string]json.RawMessage
	if json.Unmarshal(body, &f) == nil && f["t"] != nil {
		l.in <- body
		return
	}
	l.tb.Fatalf("admintest: sending %s: %d %s", b, res.StatusCode, body)
}

var errTimeout = errors.New("admintest: timed out waiting for the server")

func (l *Live) next(d time.Duration) ([]byte, error) {
	select {
	case b, ok := <-l.in:
		if !ok {
			return nil, errors.New("admintest: connection closed")
		}
		l.Frames = append(l.Frames, string(b))
		return b, nil
	case <-time.After(d):
		return nil, errTimeout
	}
}

func (l *Live) await(match func(map[string]json.RawMessage) bool) map[string]json.RawMessage {
	l.tb.Helper()
	for {
		b, err := l.next(5 * time.Second)
		if err != nil {
			l.tb.Fatalf("%v", err)
		}
		var f map[string]json.RawMessage
		if json.Unmarshal(b, &f) == nil && match(f) {
			return f
		}
	}
}

// Push sends a named event to the view's HandleEvent and returns the
// server's answer: its diff or error frame, a following redirect, and the
// events the view pushed.
func (l *Live) Push(name string, payload any) Frame {
	l.tb.Helper()
	l.ref++
	ref := l.ref
	l.send(map[string]any{"t": "push", "ref": ref, "n": name, "p": payload})
	return l.answer(ref)
}

// Submit submits the form whose data-f-submit reference is handler, as
// the page would, with form as its fields, and returns the answer like
// Push. Find handler in HTML with HandlerRef.
func (l *Live) Submit(handler string, form map[string]string) Frame {
	l.tb.Helper()
	l.ref++
	ref := l.ref
	l.send(map[string]any{"t": "evt", "ref": ref, "h": handler, "form": form})
	return l.answer(ref)
}

// Click clicks the element whose data-f-click reference is handler.
func (l *Live) Click(handler string) Frame {
	l.tb.Helper()
	l.ref++
	ref := l.ref
	l.send(map[string]any{"t": "evt", "ref": ref, "h": handler})
	return l.answer(ref)
}

// HandlerRef returns the n-th (from 0) data-f-<event> handler reference in
// the page's first render, such as HandlerRef("submit", 0). It fails the
// test when there is none.
func (l *Live) HandlerRef(event string, n int) string {
	l.tb.Helper()
	re := regexp.MustCompile(`data-f-` + regexp.QuoteMeta(event) + `="([^"]+)"`)
	ms := re.FindAllStringSubmatch(l.HTML, -1)
	if n < 0 || n >= len(ms) {
		l.tb.Fatalf("admintest: %s has %d data-f-%s handlers, want #%d", l.path, len(ms), event, n)
		return ""
	}
	return html.UnescapeString(ms[n][1])
}

func (l *Live) answer(ref int) Frame {
	l.tb.Helper()
	want := fmt.Sprint(ref)
	f := l.await(func(f map[string]json.RawMessage) bool { return string(f["ref"]) == want })
	out := Frame{Events: map[string]json.RawMessage{}}
	b, _ := json.Marshal(f)
	out.Raw = string(b)
	var errd map[string]string
	if raw, ok := f["err"]; ok && json.Unmarshal(raw, &errd) == nil {
		out.Err = errd
	}
	if string(f["t"]) == `"err"` {
		_ = json.Unmarshal(f["d"], &out.Err)
	}
	var evs [][]json.RawMessage
	if json.Unmarshal(f["e"], &evs) == nil {
		for _, e := range evs {
			var n string
			if len(e) == 2 && json.Unmarshal(e[0], &n) == nil {
				out.Events[n] = e[1]
			}
		}
	}
	if b, err := l.next(150 * time.Millisecond); err == nil {
		var rf struct{ T, To string }
		if json.Unmarshal(b, &rf) == nil && rf.T == "redirect" {
			out.Redirect = rf.To
		}
	}
	return out
}

// Put sends body to path as the page would: with its CSRF token and the
// user, the way the upload component sends a direct upload.
func (l *Live) Put(path, contentType string, body []byte) *Response {
	l.tb.Helper()
	req, _ := http.NewRequest(http.MethodPut, l.c.srv.URL+path, bytes.NewReader(body))
	l.headers(req)
	req.Header.Set("Content-Type", contentType)
	return l.c.do(req)
}

// AwaitEvent returns the payload of the next pushed event called name that
// the test has not awaited yet, such as the toast of a queued run that
// finished on a worker, waiting up to d for it. ok is false on timeout.
func (l *Live) AwaitEvent(name string, d time.Duration) (payload json.RawMessage, ok bool) {
	l.tb.Helper()
	deadline := time.Now().Add(d)
	for {
		for l.seen < len(l.Frames) {
			b := l.Frames[l.seen]
			l.seen++
			if p, ok := eventIn([]byte(b), name); ok {
				return p, true
			}
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, false
		}
		if _, err := l.next(left); err != nil {
			return nil, false
		}
	}
}

func eventIn(frame []byte, name string) (json.RawMessage, bool) {
	var f map[string]json.RawMessage
	if json.Unmarshal(frame, &f) != nil {
		return nil, false
	}
	var evs [][]json.RawMessage
	if json.Unmarshal(f["e"], &evs) != nil {
		return nil, false
	}
	for _, e := range evs {
		var n string
		if len(e) == 2 && json.Unmarshal(e[0], &n) == nil && n == name {
			return e[1], true
		}
	}
	return nil, false
}
