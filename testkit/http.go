package testkit

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Response is the reply to an in-process request.
type Response struct {
	tb     testing.TB
	Status int
	Header http.Header
	Body   []byte
}

// Text returns the body as a string.
func (r *Response) Text() string { return string(r.Body) }

// JSON decodes the body into v and fails the test when it is not JSON.
func (r *Response) JSON(v any) {
	r.tb.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		r.tb.Fatalf("testkit: response body is not JSON (%v): %s", err, r.Body)
	}
}

// RequireStatus fails the test unless the status is want.
func (r *Response) RequireStatus(want int) *Response {
	r.tb.Helper()
	if r.Status != want {
		r.tb.Fatalf("testkit: status = %d, want %d; body: %s", r.Status, want, r.Body)
	}
	return r
}

// Do sends req to h in process, with no network.
func Do(tb testing.TB, h http.Handler, req *http.Request) *Response {
	tb.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	res := rec.Result()
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return &Response{tb: tb, Status: res.StatusCode, Header: res.Header, Body: body}
}

func request(tb testing.TB, method, path string, body io.Reader, hdr []string) *http.Request {
	tb.Helper()
	if len(hdr)%2 != 0 {
		tb.Fatalf("testkit: headers must be name, value pairs: %v", hdr)
	}
	req := httptest.NewRequest(method, path, body)
	for i := 0; i < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	return req
}

// Get sends GET path to the app. hdr is name, value pairs.
func (tk *TK) Get(path string, hdr ...string) *Response {
	tk.tb.Helper()
	return Do(tk.tb, tk.Handler(), request(tk.tb, http.MethodGet, path, nil, hdr))
}

// PostJSON sends v as a JSON POST body to the app.
func (tk *TK) PostJSON(path string, v any, hdr ...string) *Response {
	tk.tb.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		tk.tb.Fatalf("testkit: encoding the request: %v", err)
	}
	hdr = append([]string{"Content-Type", "application/json"}, hdr...)
	return Do(tk.tb, tk.Handler(), request(tk.tb, http.MethodPost, path, bytes.NewReader(b), hdr))
}

// PostForm sends form as a urlencoded POST body to the app.
func (tk *TK) PostForm(path string, form map[string]string, hdr ...string) *Response {
	tk.tb.Helper()
	var parts []string
	for k, v := range form {
		parts = append(parts, urlEscape(k)+"="+urlEscape(v))
	}
	hdr = append([]string{"Content-Type", "application/x-www-form-urlencoded"}, hdr...)
	return Do(tk.tb, tk.Handler(), request(tk.tb, http.MethodPost, path, strings.NewReader(strings.Join(parts, "&")), hdr))
}
