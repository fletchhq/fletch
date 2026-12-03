package router

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ETagMode selects how Cache computes an ETag.
type ETagMode int

const (
	// ETagStrong hashes the body and emits a strong validator. The default.
	ETagStrong ETagMode = iota
	// ETagWeak emits a weak validator (W/"...").
	ETagWeak
	// ETagOff sets Cache-Control only and never touches ETag or 304.
	ETagOff
)

// DefaultCacheBodyLimit is how much of a response Cache buffers to compute an
// ETag. A larger response is sent as it is, without an ETag.
const DefaultCacheBodyLimit = 4 << 20

// CachePolicy describes a Cache-Control header and the ETag behavior of
// Cache. Durations are sent in whole seconds; zero omits the directive.
type CachePolicy struct {
	Public, Private      bool
	NoCache, NoStore     bool
	MustRevalidate       bool
	Immutable            bool
	MaxAge, SMaxAge      time.Duration
	StaleWhileRevalidate time.Duration
	StaleIfError         time.Duration
	ETag                 ETagMode
	// BodyLimit caps the buffered body; zero means DefaultCacheBodyLimit.
	BodyLimit int
}

// String renders the Cache-Control value.
func (p CachePolicy) String() string {
	var d []string
	add := func(on bool, v string) {
		if on {
			d = append(d, v)
		}
	}
	secs := func(name string, v time.Duration) {
		if v > 0 {
			d = append(d, name+"="+strconv.FormatInt(int64(v/time.Second), 10))
		}
	}
	add(p.NoStore, "no-store")
	add(p.NoCache, "no-cache")
	add(p.Public && !p.Private, "public")
	add(p.Private, "private")
	secs("max-age", p.MaxAge)
	secs("s-maxage", p.SMaxAge)
	secs("stale-while-revalidate", p.StaleWhileRevalidate)
	secs("stale-if-error", p.StaleIfError)
	add(p.MustRevalidate, "must-revalidate")
	add(p.Immutable, "immutable")
	return strings.Join(d, ", ")
}

// ETagOf returns the validator for body: a base64url SHA-256 prefix in
// quotes, prefixed W/ when weak.
func ETagOf(body []byte, weak bool) string {
	sum := sha256.Sum256(body)
	tag := `"` + base64.RawURLEncoding.EncodeToString(sum[:16]) + `"`
	if weak {
		return "W/" + tag
	}
	return tag
}

// etagMatches reports whether an If-None-Match header matches etag, using the
// weak comparison RFC 9110 requires for If-None-Match.
func etagMatches(header, etag string) bool {
	strip := func(s string) string { return strings.TrimPrefix(strings.TrimSpace(s), "W/") }
	want := strip(etag)
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "*" || strip(part) == want {
			return true
		}
	}
	return false
}

// Cache returns middleware that sets Cache-Control from p and, for GET and
// HEAD requests answered with 200, adds an ETag (unless the handler set one)
// and answers 304 Not Modified when If-None-Match matches. Responses over
// the body limit, and other statuses, pass through with only Cache-Control
// set on 200s. Cache-Control is not added to error responses.
func Cache(p CachePolicy) func(http.Handler) http.Handler {
	cc := p.String()
	limit := p.BodyLimit
	if limit <= 0 {
		limit = DefaultCacheBodyLimit
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				next.ServeHTTP(w, r)
				return
			}
			bw := &cacheWriter{ResponseWriter: w, limit: limit, cc: cc, etag: p.ETag, req: r}
			next.ServeHTTP(bw, r)
			bw.finish()
		})
	}
}

type cacheWriter struct {
	http.ResponseWriter
	limit       int
	cc          string
	etag        ETagMode
	req         *http.Request
	status      int
	buf         bytes.Buffer
	passthrough bool
	wrote       bool
}

func (w *cacheWriter) WriteHeader(code int) {
	if w.status != 0 || w.passthrough {
		return
	}
	if code < 200 {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.status = code
	if code != http.StatusOK {
		w.startPassthrough()
	}
}

func (w *cacheWriter) startPassthrough() {
	if w.passthrough {
		return
	}
	w.passthrough = true
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status == http.StatusOK && w.cc != "" && w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", w.cc)
	}
	w.ResponseWriter.WriteHeader(w.status)
	if w.buf.Len() > 0 {
		w.ResponseWriter.Write(w.buf.Bytes())
		w.buf.Reset()
	}
}

func (w *cacheWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.passthrough {
		return w.ResponseWriter.Write(b)
	}
	if w.etag == ETagOff || w.buf.Len()+len(b) > w.limit {
		w.buf.Write(b)
		w.startPassthrough()
		return len(b), nil
	}
	return w.buf.Write(b)
}

func (w *cacheWriter) Flush() {
	w.startPassthrough()
	http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *cacheWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *cacheWriter) finish() {
	if w.passthrough {
		return
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	h := w.Header()
	if w.cc != "" && h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", w.cc)
	}
	if w.etag != ETagOff {
		tag := h.Get("ETag")
		if tag == "" {
			tag = ETagOf(w.buf.Bytes(), w.etag == ETagWeak)
			h.Set("ETag", tag)
		}
		if inm := w.req.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, tag) {
			for _, k := range []string{"Content-Length", "Content-Type", "Content-Encoding", "Content-Language"} {
				h.Del(k)
			}
			w.ResponseWriter.WriteHeader(http.StatusNotModified)
			return
		}
	}
	h.Set("Content-Length", strconv.Itoa(w.buf.Len()))
	w.ResponseWriter.WriteHeader(w.status)
	if w.req.Method != http.MethodHead {
		w.ResponseWriter.Write(w.buf.Bytes())
	}
}
