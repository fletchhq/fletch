package storage

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
)

// activeTypes can run script when a browser opens them directly.
var activeTypes = []string{"text/html", "application/xhtml+xml", "image/svg+xml", "text/xml", "application/xml", "text/javascript", "application/javascript"}

// ServeObject writes the object at key to w for a GET or HEAD request,
// with Range (206 and 416), ETag and If-None-Match (304), Last-Modified,
// Content-Type, Content-Disposition, and Cache-Control. Content that could
// run script is served under a sandbox CSP.
func ServeObject(w http.ResponseWriter, r *http.Request, store Store, key string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	meta, err := StatMeta(r.Context(), store, key)
	if err != nil {
		serveError(w, err)
		return
	}
	h := w.Header()
	ct := meta.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	if mt, _, _ := mime.ParseMediaType(ct); isActive(mt) {
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	}
	if meta.ETag != "" {
		h.Set("ETag", meta.ETag)
	}
	if meta.CacheControl != "" {
		h.Set("Cache-Control", meta.CacheControl)
	}
	if meta.ContentDisposition != "" {
		h.Set("Content-Disposition", meta.ContentDisposition)
	}
	rs := &rangeSeeker{r: r, store: store, key: meta.Key, size: meta.Size}
	if rs.key == "" {
		rs.key = key
	}
	defer rs.close()
	http.ServeContent(w, r, "", meta.ModTime, rs)
}

func isActive(mt string) bool {
	for _, t := range activeTypes {
		if mt == t {
			return true
		}
	}
	return strings.HasSuffix(mt, "+xml")
}

func serveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, ErrInvalidKey):
		http.Error(w, "bad key", http.StatusBadRequest)
	default:
		http.Error(w, "storage error", http.StatusInternalServerError)
	}
}

// rangeSeeker lets http.ServeContent seek an object without loading it:
// each read after a seek opens a range from the new position.
type rangeSeeker struct {
	r     *http.Request
	store Store
	key   string
	size  int64
	pos   int64
	rc    io.ReadCloser
}

func (s *rangeSeeker) Seek(offset int64, whence int) (int64, error) {
	var p int64
	switch whence {
	case io.SeekStart:
		p = offset
	case io.SeekCurrent:
		p = s.pos + offset
	case io.SeekEnd:
		p = s.size + offset
	}
	if p < 0 {
		return 0, ErrInvalidRange
	}
	if p != s.pos {
		s.close()
	}
	s.pos = p
	return p, nil
}

func (s *rangeSeeker) Read(p []byte) (int, error) {
	if s.pos >= s.size {
		return 0, io.EOF
	}
	if s.rc == nil {
		rc, _, err := OpenRange(s.r.Context(), s.store, s.key, s.pos, 0)
		if err != nil {
			return 0, err
		}
		s.rc = rc
	}
	n, err := s.rc.Read(p)
	s.pos += int64(n)
	return n, err
}

func (s *rangeSeeker) close() {
	if s.rc != nil {
		s.rc.Close()
		s.rc = nil
	}
}
