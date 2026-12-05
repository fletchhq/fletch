package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/fletchhq/fletch/storage"
)

var sha256HexRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// DirectUploadRequest declares a file a client will upload straight to
// storage.
type DirectUploadRequest struct {
	// Disk is the disk name; empty means the default disk.
	Disk        string `json:"-"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	ByteSize    int64  `json:"byte_size"`
	// Checksum is the optional hex SHA-256 the confirmed object must match.
	Checksum string            `json:"checksum,omitempty"`
	Metadata map[string]string `json:"-"`
	// Method is "PUT" (default) or "POST" for a browser form upload.
	Method string `json:"method,omitempty"`
	// Expires is how long the upload URL lasts; zero means 15 minutes.
	Expires time.Duration `json:"-"`
}

// DirectUpload is a pending blob and how to upload its bytes. A PUT sends
// Headers; a POST sends Fields first and the file last as "file".
type DirectUpload struct {
	Blob    Blob              `json:"blob"`
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	Fields  map[string]string `json:"fields,omitempty"`
	Expires time.Time         `json:"expires"`
}

func validateDirectUpload(req DirectUploadRequest) error {
	if req.ByteSize <= 0 {
		return errors.New("blob: direct upload needs a positive byte_size")
	}
	if req.Checksum != "" && !sha256HexRE.MatchString(req.Checksum) {
		return errors.New("blob: checksum must be 64 lowercase hex characters (SHA-256)")
	}
	if req.ContentType != "" {
		if _, _, err := mime.ParseMediaType(req.ContentType); err != nil || strings.ContainsAny(req.ContentType, "\r\n") {
			return fmt.Errorf("blob: invalid content_type %q", req.ContentType)
		}
	}
	if m := strings.ToUpper(req.Method); m != "" && m != http.MethodPut && m != http.MethodPost {
		return fmt.Errorf("blob: method must be PUT or POST, not %q", req.Method)
	}
	return nil
}

// CreateDirectUpload records a pending blob and signs an upload of
// exactly ByteSize bytes of ContentType to the blob's staging key. The
// disk must implement storage.UploadSigner (storage.SignedDisk,
// storage/s3).
func (s *Service) CreateDirectUpload(ctx context.Context, req DirectUploadRequest) (DirectUpload, error) {
	if err := validateDirectUpload(req); err != nil {
		return DirectUpload{}, err
	}
	method := strings.ToUpper(req.Method)
	if method == "" {
		method = http.MethodPut
	}
	disk, st, err := s.disk(req.Disk)
	if err != nil {
		return DirectUpload{}, err
	}
	signer, ok := st.(storage.UploadSigner)
	if !ok {
		return DirectUpload{}, fmt.Errorf("%w: disk %q cannot sign uploads", storage.ErrUnsupported, disk)
	}
	id, err := newID()
	if err != nil {
		return DirectUpload{}, err
	}
	b := Blob{
		ID: id, Key: stagingKeyFor(id), Disk: disk, Filename: SanitizeFilename(req.Filename), ContentType: req.ContentType,
		ByteSize: req.ByteSize, Checksum: req.Checksum, Metadata: cloneMap(req.Metadata), Status: StatusPending, CreatedAt: s.now().UTC(),
	}
	opts := storage.UploadSignOptions{Expires: req.Expires, ContentType: req.ContentType, MinSize: req.ByteSize, MaxSize: req.ByteSize}
	out := DirectUpload{Method: method}
	if method == http.MethodPut {
		up, err := signer.PresignPut(ctx, b.Key, opts)
		if err != nil {
			return DirectUpload{}, err
		}
		out.URL, out.Headers, out.Expires = up.URL, up.Headers, up.Expires
	} else {
		post, err := signer.PresignPost(ctx, b.Key, opts)
		if err != nil {
			return DirectUpload{}, err
		}
		out.URL, out.Fields, out.Expires = post.URL, post.Fields, post.Expires
	}
	exp := out.Expires.UTC()
	b.ExpiresAt = &exp
	if err := s.repo.CreateBlob(ctx, b); err != nil {
		return DirectUpload{}, err
	}
	out.Blob = b
	return out, nil
}

// verifyReader hashes, counts, and keeps the first 512 bytes of what it
// reads.
type verifyReader struct {
	r    io.Reader
	h    hash.Hash
	n    int64
	head []byte
}

func (v *verifyReader) Read(p []byte) (int, error) {
	n, err := v.r.Read(p)
	v.h.Write(p[:n])
	v.n += int64(n)
	if room := 512 - len(v.head); room > 0 {
		v.head = append(v.head, p[:min(n, room)]...)
	}
	return n, err
}

// ConfirmDirectUpload verifies the staged upload against its pending blob
// (it exists, has the declared size, bytes of the declared media type, and
// the declared SHA-256 when one was given) and marks the blob ready. The
// verified bytes are read once and written to a key of their own, so a
// later upload with the same credential, which still writes the staging
// key, cannot change a ready blob. A ready blob is returned as is. On a
// mismatch the staged object is deleted and the blob stays pending, so the
// client may upload again while the URL lasts.
func (s *Service) ConfirmDirectUpload(ctx context.Context, blobID string) (Blob, error) {
	b, err := s.repo.FindBlob(ctx, blobID)
	if err != nil {
		return Blob{}, err
	}
	switch b.Status {
	case StatusReady:
		return b, nil
	case StatusPending:
	default:
		return Blob{}, ErrNotFound
	}
	st, err := s.disks.Disk(b.Disk)
	if err != nil {
		return Blob{}, err
	}
	stage := stagingKeyFor(b.ID)
	rc, err := st.Open(ctx, stage)
	if errors.Is(err, storage.ErrNotFound) {
		return Blob{}, ErrUploadMissing
	}
	if err != nil {
		return Blob{}, err
	}
	nonce, err := newID()
	if err != nil {
		rc.Close()
		return Blob{}, err
	}
	final := promotedKeyFor(b.ID, nonce)
	v := &verifyReader{r: io.LimitReader(rc, b.ByteSize+1), h: sha256.New()}
	meta, err := storage.PutWithOptions(ctx, st, final, v, storage.PutOptions{ContentType: b.ContentType})
	rc.Close()
	cleanup := context.WithoutCancel(ctx)
	if err != nil {
		_ = st.Delete(cleanup, final)
		return Blob{}, err
	}
	reject := func(format string, args ...any) (Blob, error) {
		_ = storage.DeleteMany(cleanup, st, []string{final, stage})
		return Blob{}, fmt.Errorf("%w: "+format, append([]any{ErrUploadMismatch}, args...)...)
	}
	if v.n != b.ByteSize {
		return reject("size is %d bytes or more, declared %d", v.n, b.ByteSize)
	}
	contentType := b.ContentType
	if contentType != "" {
		if !storage.ContentTypeMatches(contentType, v.head) {
			return reject("content type of the bytes is %q, declared %q", http.DetectContentType(v.head), contentType)
		}
	} else if contentType = meta.ContentType; contentType == "" {
		contentType = storage.DetectContentType(b.Filename, v.head)
	}
	checksum := hex.EncodeToString(v.h.Sum(nil))
	if b.Checksum != "" && checksum != b.Checksum {
		return reject("SHA-256 is %s, declared %s", checksum, b.Checksum)
	}
	ok, err := s.repo.MarkReady(ctx, b.ID, final, v.n, checksum, contentType)
	if err != nil || !ok {
		_ = st.Delete(cleanup, final)
		if err != nil {
			return Blob{}, err
		}
		return s.repo.FindBlob(ctx, b.ID)
	}
	_ = st.Delete(cleanup, stage)
	b.Status, b.Key, b.ByteSize, b.Checksum, b.ContentType = StatusReady, final, v.n, checksum, contentType
	return b, nil
}

// DirectUploadHandlerOptions configures DirectUploadHandler.
type DirectUploadHandlerOptions struct {
	// Disk receives the uploads; empty means the default disk.
	Disk string
	// MaxSize caps byte_size. Zero means 100 MiB.
	MaxSize int64
	// AllowedContentTypes, when set, lists the media types a client may
	// declare; "image/*" allows a whole family.
	AllowedContentTypes []string
	// Authorize, when set, runs first; an error answers 403.
	Authorize func(*http.Request) error
	// Expires is how long upload URLs last; zero means 15 minutes.
	Expires time.Duration
}

// DirectUploadHandler serves two JSON endpoints, wherever it is mounted:
//
//	POST <mount>              {"filename", "content_type", "byte_size", "checksum", "method"}
//	                          -> 201 DirectUpload
//	POST <mount>/<id>/confirm -> 200 Blob
//
// Errors answer {"error": "..."}. Mount it behind authentication or set
// Authorize: anyone who can call it can store files.
func (s *Service) DirectUploadHandler(opts DirectUploadHandlerOptions) http.Handler {
	maxSize := opts.MaxSize
	if maxSize <= 0 {
		maxSize = 100 << 20
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if opts.Authorize != nil {
			if err := opts.Authorize(r); err != nil {
				writeJSONError(w, http.StatusForbidden, "forbidden")
				return
			}
		}
		if id, isConfirm := confirmID(r.URL.Path); isConfirm {
			if id == "" {
				writeJSONError(w, http.StatusNotFound, "unknown blob")
				return
			}
			b, err := s.ConfirmDirectUpload(r.Context(), id)
			switch {
			case errors.Is(err, ErrNotFound):
				writeJSONError(w, http.StatusNotFound, "unknown blob")
			case errors.Is(err, ErrUploadMissing), errors.Is(err, ErrUploadMismatch):
				writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
			case err != nil:
				writeJSONError(w, http.StatusInternalServerError, "internal error")
			default:
				writeJSON(w, http.StatusOK, b)
			}
			return
		}
		var req DirectUploadRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || dec.Decode(&struct{}{}) != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if req.ByteSize > maxSize {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("byte_size exceeds %d", maxSize))
			return
		}
		if len(opts.AllowedContentTypes) > 0 && !allowedType(req.ContentType, opts.AllowedContentTypes) {
			writeJSONError(w, http.StatusUnsupportedMediaType, "content_type not allowed")
			return
		}
		req.Disk, req.Expires = opts.Disk, opts.Expires
		if err := validateDirectUpload(req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		up, err := s.CreateDirectUpload(r.Context(), req)
		switch {
		case errors.Is(err, storage.ErrUnsupported), errors.Is(err, storage.ErrUnknownDisk):
			writeJSONError(w, http.StatusInternalServerError, "uploads are not configured")
			return
		case err != nil:
			writeJSONError(w, http.StatusInternalServerError, "internal error")
			return
		}
		writeJSON(w, http.StatusCreated, up)
	})
}

// confirmID reports whether p is a confirm path, and its blob ID when the
// ID is well formed.
func confirmID(p string) (string, bool) {
	rest, ok := strings.CutSuffix(strings.TrimRight(p, "/"), "/confirm")
	if !ok {
		return "", false
	}
	id := rest[strings.LastIndex(rest, "/")+1:]
	if _, err := hex.DecodeString(id); err != nil || len(id) != 32 {
		return "", true
	}
	return id, true
}

func allowedType(ct string, allowed []string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	for _, a := range allowed {
		if a == mt {
			return true
		}
		if family, ok := strings.CutSuffix(a, "/*"); ok && strings.HasPrefix(mt, family+"/") {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
