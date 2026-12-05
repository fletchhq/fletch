package testkit

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/textproto"
	"net/url"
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

// FilePart is one uploaded file of a multipart request.
type FilePart struct {
	Field       string
	Filename    string
	ContentType string // default application/octet-stream
	Body        []byte
}

func multipartBody(tb testing.TB, fields map[string]string, files []FilePart) (contentType string, body []byte) {
	tb.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			tb.Fatalf("testkit: multipart field %q: %v", k, err)
		}
	}
	for _, f := range files {
		ct := f.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="`+quoteEscaper.Replace(f.Field)+`"; filename="`+quoteEscaper.Replace(f.Filename)+`"`)
		h.Set("Content-Type", ct)
		part, err := w.CreatePart(h)
		if err != nil {
			tb.Fatalf("testkit: multipart file %q: %v", f.Filename, err)
		}
		_, _ = part.Write(f.Body)
	}
	if err := w.Close(); err != nil {
		tb.Fatalf("testkit: multipart: %v", err)
	}
	return w.FormDataContentType(), buf.Bytes()
}

var quoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// PostMultipart sends a multipart/form-data POST with fields and files.
func (tk *TK) PostMultipart(path string, fields map[string]string, files ...FilePart) *Response {
	tk.tb.Helper()
	ct, body := multipartBody(tk.tb, fields, files)
	return Do(tk.tb, tk.Handler(), request(tk.tb, http.MethodPost, path, bytes.NewReader(body), []string{"Content-Type", ct}))
}

// Browser is an in-process HTTP client that keeps cookies between requests
// and follows redirects, like a browser, with no network.
type Browser struct {
	tk     *TK
	jar    *cookiejar.Jar
	follow bool
}

// Browser returns a new client with an empty cookie jar. It follows up to ten
// redirects; FollowRedirects(false) turns that off.
func (tk *TK) Browser() *Browser {
	jar, _ := cookiejar.New(nil)
	return &Browser{tk: tk, jar: jar, follow: true}
}

// FollowRedirects sets whether 301, 302, 303, 307, and 308 are followed. It
// returns b.
func (b *Browser) FollowRedirects(on bool) *Browser { b.follow = on; return b }

// Cookie returns the value of the named cookie the browser would send to the
// app's root path, or "".
func (b *Browser) Cookie(name string) string {
	for _, c := range b.jar.Cookies(browserURL("/")) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func browserURL(path string) *url.URL {
	u, err := url.Parse("https://example.com" + path)
	if err != nil {
		return &url.URL{Scheme: "https", Host: "example.com", Path: "/"}
	}
	return u
}

// Get sends GET path. hdr is name, value pairs.
func (b *Browser) Get(path string, hdr ...string) *Response {
	b.tk.tb.Helper()
	return b.Do(request(b.tk.tb, http.MethodGet, path, nil, hdr))
}

// Post sends body with contentType as a POST.
func (b *Browser) Post(path, contentType string, body []byte, hdr ...string) *Response {
	b.tk.tb.Helper()
	hdr = append([]string{"Content-Type", contentType}, hdr...)
	return b.Do(request(b.tk.tb, http.MethodPost, path, bytes.NewReader(body), hdr))
}

// PostForm sends form as a urlencoded POST.
func (b *Browser) PostForm(path string, form map[string]string, hdr ...string) *Response {
	b.tk.tb.Helper()
	v := url.Values{}
	for k, val := range form {
		v.Set(k, val)
	}
	return b.Post(path, "application/x-www-form-urlencoded", []byte(v.Encode()), hdr...)
}

// PostMultipart sends a multipart/form-data POST with fields and files.
func (b *Browser) PostMultipart(path string, fields map[string]string, files ...FilePart) *Response {
	b.tk.tb.Helper()
	ct, body := multipartBody(b.tk.tb, fields, files)
	return b.Post(path, ct, body)
}

// Do sends req with the jar's cookies, stores the cookies of the reply, and
// follows redirects to the app when enabled.
func (b *Browser) Do(req *http.Request) *Response {
	b.tk.tb.Helper()
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	for hop := 0; ; hop++ {
		if body != nil {
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
		u := browserURL(req.URL.RequestURI())
		for _, c := range b.jar.Cookies(u) {
			req.AddCookie(c)
		}
		res := Do(b.tk.tb, b.tk.Handler(), req)
		b.jar.SetCookies(u, (&http.Response{Header: res.Header}).Cookies())
		loc := res.Header.Get("Location")
		switch res.Status {
		case 301, 302, 303, 307, 308:
		default:
			loc = ""
		}
		if !b.follow || loc == "" || hop >= 10 {
			return res
		}
		next, err := u.Parse(loc)
		if err != nil || next.Host != u.Host {
			return res
		}
		method, nbody := http.MethodGet, []byte(nil)
		hdr := []string{}
		if res.Status == 307 || res.Status == 308 {
			method, nbody = req.Method, body
			if ct := req.Header.Get("Content-Type"); ct != "" {
				hdr = []string{"Content-Type", ct}
			}
		}
		var rd io.Reader
		if nbody != nil {
			rd = bytes.NewReader(nbody)
		}
		req = request(b.tk.tb, method, next.RequestURI(), rd, hdr)
		body = nbody
	}
}
