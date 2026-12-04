package admin

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/storage"
)

// Upload configures a File or Image field. Keys are minted by the server
// as <Prefix>/<yyyy>/<mm>/<random>.<ext>; the browser never names one.
type Upload struct {
	Prefix string
	// MaxBytes is the largest accepted file. Required.
	MaxBytes int64
	// Accept is the MIME allow-list, checked against the file's bytes, not
	// the browser's claim. Image defaults to JPEG, PNG, WebP, and GIF.
	Accept     []string
	Visibility storage.Visibility
	// Preset is the images preset of thumbnails (Image only).
	Preset string
}

const uploadTTL = 15 * time.Minute

var defaultImageTypes = []string{"image/jpeg", "image/png", "image/webp", "image/gif"}

func fileField[T any](kind, name string, get Getter[T, string], u Upload) *Field[T, string] {
	f := newField(kind, name, get, stringCodec)
	if kind == kindImage && len(u.Accept) == 0 {
		u.Accept = defaultImageTypes
	}
	f.upload = &u
	if u.MaxBytes <= 0 {
		f.errs = append(f.errs, fmt.Errorf("field %q: Upload needs MaxBytes", name))
	}
	if len(u.Accept) == 0 {
		f.errs = append(f.errs, fmt.Errorf("field %q: Upload needs Accept", name))
	}
	for _, t := range u.Accept {
		if mt, _, err := mime.ParseMediaType(t); err != nil || mt != t || strings.Contains(t, "*") {
			f.errs = append(f.errs, fmt.Errorf("field %q: Accept %q is not a MIME type", name, t))
		}
	}
	if u.Prefix != "" {
		if _, err := storage.ValidateKey(strings.Trim(u.Prefix, "/") + "/x"); err != nil {
			f.errs = append(f.errs, fmt.Errorf("field %q: Upload prefix: %w", name, err))
		}
	}
	return f
}

// File is a stored file, kept by its storage key.
func File[T any](name string, get Getter[T, string], u Upload) *Field[T, string] {
	return fileField(kindFile, name, get, u)
}

// Image is a stored image, kept by its storage key, shown as a thumbnail.
func Image[T any](name string, get Getter[T, string], u Upload) *Field[T, string] {
	return fileField(kindImage, name, get, u)
}

func (f *Field[T, V]) fileCell(ctx context.Context, env *renderEnv, c cellData, row *T, v V) cellData {
	key, _ := any(v).(string)
	if key == "" {
		c.Kind, c.Text = "null", "—"
		return c
	}
	c.Kind, c.Text = "file", path.Base(key)
	if env.fileURL != nil {
		c.Href = env.fileURL(row, f.name)
	}
	if f.kind == kindImage {
		c.Kind, c.Text = "image", f.displayLabel()
		if env.thumbs && c.Href != "" {
			c.Href += "?thumb=1"
		}
	}
	return c
}

var thumbOp = images.Op{Width: 160, Height: 160, Fit: images.Cover}

type imageGrantKey struct{}

// ImageAuthorizer lets the image service render the thumbnails of a panel's
// Image fields. The panel serves each thumbnail from its own route, after
// the subject's view check on the record, and grants that one key for that
// one request; other Stored refs go to next, or are refused when next is
// nil. Pass it to images.WithAuthorizer.
func ImageAuthorizer(next images.Authorizer) images.Authorizer {
	return images.AuthorizerFunc(func(ctx context.Context, ref images.Ref) error {
		if key, ok := ctx.Value(imageGrantKey{}).(string); ok && ref == images.Stored(key) {
			return nil
		}
		if next == nil {
			return errors.New("admin: no grant for this image")
		}
		return next.Authorize(ctx, ref)
	})
}

// serveThumb renders key through the image service under a grant for this
// request. When the service refuses, because the app did not install
// ImageAuthorizer, it serves the original instead.
func (p *Panel) serveThumb(w http.ResponseWriter, r *http.Request, key string) {
	u, err := p.images.URL(r.Context(), images.Stored(key), thumbOp)
	if err == nil {
		target, perr := url.Parse(u)
		if perr == nil && target.Host == "" {
			r2 := r.Clone(context.WithValue(r.Context(), imageGrantKey{}, key))
			r2.URL.Path, r2.URL.RawPath, r2.URL.RawQuery, r2.RequestURI = target.Path, target.RawPath, target.RawQuery, ""
			bw := &bufferedResponse{h: http.Header{}}
			p.images.Handler().ServeHTTP(bw, r2)
			if bw.code == 0 || bw.code == http.StatusOK {
				maps.Copy(w.Header(), bw.h)
				w.Header().Set("Cache-Control", "private, max-age=300")
				w.WriteHeader(http.StatusOK)
				w.Write(bw.buf.Bytes())
				return
			}
		}
	}
	storage.ServeObject(w, r, p.store, key)
}

// bufferedResponse holds a thumbnail until its status is known.
type bufferedResponse struct {
	h    http.Header
	code int
	buf  bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header { return b.h }
func (b *bufferedResponse) WriteHeader(code int) {
	if b.code == 0 {
		b.code = code
	}
}
func (b *bufferedResponse) Write(p []byte) (int, error) {
	if b.code == 0 {
		b.code = http.StatusOK
	}
	if b.buf.Len()+len(p) > 4<<20 {
		return 0, errors.New("admin: thumbnail too large")
	}
	return b.buf.Write(p)
}

// uploadClaims is what an upload token binds: one key, for one field of one
// resource, for one subject, until it expires.
type uploadClaims struct {
	Panel    string `json:"p"`
	Resource string `json:"r"`
	Field    string `json:"f"`
	Subject  string `json:"s"`
	Key      string `json:"k"`
	Type     string `json:"t"`
	Exp      int64  `json:"e"`
}

func (p *Panel) signingKey() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.uploadKey == nil {
		p.uploadKey = make([]byte, 32)
		rand.Read(p.uploadKey)
	}
	return p.uploadKey
}

func (p *Panel) signUpload(c uploadClaims) string {
	b, _ := json.Marshal(c)
	payload := base64.RawURLEncoding.EncodeToString(b)
	mac := hmac.New(sha256.New, p.signingKey())
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

var errBadUploadToken = errors.New("admin: invalid upload token")

// verifyUpload checks a token's signature, expiry, panel, and subject.
func (p *Panel) verifyUpload(ctx context.Context, tok string) (uploadClaims, error) {
	var c uploadClaims
	payload, sig, ok := strings.Cut(tok, ".")
	if !ok || len(tok) > 4096 {
		return c, errBadUploadToken
	}
	want := hmac.New(sha256.New, p.signingKey())
	want.Write([]byte(payload))
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, want.Sum(nil)) {
		return c, errBadUploadToken
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, errBadUploadToken
	}
	if c.Panel != p.id || c.Subject != Actor(ctx) || time.Now().Unix() > c.Exp {
		return c, errBadUploadToken
	}
	return c, nil
}

// mintKey returns a fresh key under u.Prefix for a file of type mt.
func mintKey(u *Upload, mt string, now time.Time) string {
	var b [16]byte
	rand.Read(b[:])
	ext := ""
	if exts, _ := mime.ExtensionsByType(mt); len(exts) > 0 {
		ext = exts[0]
		if mt == "image/jpeg" {
			ext = ".jpg"
		}
	}
	key := now.UTC().Format("2006/01") + "/" + hex.EncodeToString(b[:]) + ext
	if pre := strings.Trim(u.Prefix, "/"); pre != "" {
		key = pre + "/" + key
	}
	return key
}

func accepts(u *Upload, mt string) bool { return slices.Contains(u.Accept, mt) }

// signedTypes are the types the sniffer recognizes by their magic bytes
// beyond images, which storage.ContentTypeMatches already requires: a file
// declared as one must carry that signature, not merely unclassified bytes.
var signedTypes = map[string]bool{
	"application/pdf": true, "application/zip": true, "application/x-gzip": true, "application/x-rar-compressed": true,
	"application/wasm": true, "application/postscript": true, "application/ogg": true,
	"audio/mpeg": true, "audio/wave": true, "audio/aiff": true, "audio/midi": true, "video/mp4": true, "video/webm": true, "video/avi": true,
	"font/woff": true, "font/woff2": true, "font/ttf": true, "font/otf": true,
}

// sniffOK reports whether the first bytes of a file fit its declared type
// and the field's allow-list.
func sniffOK(u *Upload, declared string, head []byte) bool {
	if !accepts(u, declared) || !storage.ContentTypeMatches(declared, head) {
		return false
	}
	if signedTypes[declared] {
		got, _, _ := mime.ParseMediaType(http.DetectContentType(head))
		return got == declared
	}
	return true
}

// uploadStart is what upload.begin tells the browser: where to send the
// file, and the token to finish with.
type uploadStart struct {
	Field   string            `json:"field"`
	Token   string            `json:"token"`
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	Fields  map[string]string `json:"fields,omitempty"`
}

var errUploadRefused = errors.New("admin: upload refused")

// beginUpload mints a key and a token for a file the subject is about to
// upload into field, after checking the field, the size, and the type.
func (p *Panel) beginUpload(ctx context.Context, resource string, f *fieldMeta, name, mt string, size int64) (uploadStart, error) {
	u := f.upload
	if p.store == nil || u == nil {
		return uploadStart{}, ErrNotFound
	}
	mt, _, _ = mime.ParseMediaType(mt)
	if size <= 0 || size > u.MaxBytes {
		return uploadStart{}, FieldError(f.name, "must be at most "+byteSize(u.MaxBytes))
	}
	if !accepts(u, mt) {
		return uploadStart{}, FieldError(f.name, "must be one of "+acceptText(u))
	}
	now := time.Now()
	key := mintKey(u, mt, now)
	rec := UploadRecord{Key: key, Panel: p.id, Resource: resource, Field: f.name, Subject: Actor(ctx), ContentType: mt, Size: size}
	if err := p.stateStore().Uploads().Begin(ctx, rec); err != nil {
		return uploadStart{}, err
	}
	tok := p.signUpload(uploadClaims{Panel: p.id, Resource: resource, Field: f.name, Subject: Actor(ctx), Key: key, Type: mt, Exp: now.Add(uploadTTL).Unix()})
	st := uploadStart{Field: f.name, Token: tok, Method: http.MethodPut, URL: p.path + "/_upload/" + tok}
	if signer, ok := p.store.(storage.UploadSigner); ok {
		// The exact size: an S3 PUT signature can pin one length but not a range.
		pu, err := signer.PresignPut(ctx, key, storage.UploadSignOptions{ContentType: mt, MinSize: size, MaxSize: size, Expires: uploadTTL})
		switch {
		case err == nil:
			st.Method, st.URL, st.Headers = pu.Method, pu.URL, pu.Headers
			if st.Method == "" {
				st.Method = http.MethodPut
			}
		case !errors.Is(err, storage.ErrUnsupported):
			return uploadStart{}, err
		}
	}
	return st, nil
}

// finishUpload checks that the token's object arrived intact: it exists,
// fits MaxBytes, and its bytes match the declared type. A bad object is
// deleted. It returns the key the form may now use.
func (p *Panel) finishUpload(ctx context.Context, resource string, f *fieldMeta, tok string) (string, error) {
	c, err := p.verifyUpload(ctx, tok)
	if err != nil || c.Resource != resource || c.Field != f.name || f.upload == nil {
		return "", errBadUploadToken
	}
	rec, err := p.stateStore().Uploads().Get(ctx, c.Key)
	if err != nil || rec.Committed || rec.Subject != c.Subject {
		return "", errBadUploadToken
	}
	meta, err := storage.StatMeta(ctx, p.store, c.Key)
	if err != nil {
		return "", FieldError(f.name, "The upload did not arrive. Try again.")
	}
	if meta.Size > f.upload.MaxBytes {
		p.store.Delete(ctx, c.Key)
		return "", FieldError(f.name, "must be at most "+byteSize(f.upload.MaxBytes))
	}
	head, err := readHead(ctx, p.store, c.Key)
	if err != nil {
		return "", err
	}
	if !sniffOK(f.upload, c.Type, head) {
		p.store.Delete(ctx, c.Key)
		return "", FieldError(f.name, "The file's contents do not match "+acceptText(f.upload)+".")
	}
	return c.Key, nil
}

func readHead(ctx context.Context, store storage.Store, key string) ([]byte, error) {
	rc, err := store.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	head := make([]byte, 512)
	n, err := io.ReadFull(rc, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return head[:n], nil
}

// serveUpload takes a direct upload (PUT) or shows an uploaded file that
// is not saved yet (GET), for the token's subject only.
func (p *Panel) serveUpload(w http.ResponseWriter, r *http.Request, tok string) {
	ctx := r.Context()
	c, err := p.verifyUpload(ctx, tok)
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	rt, ok := p.bySlug[c.Resource]
	if !ok {
		http.NotFound(w, r)
		return
	}
	f := rt.fieldMeta(c.Field)
	if f == nil || f.upload == nil || p.store == nil {
		http.NotFound(w, r)
		return
	}
	rec, err := p.stateStore().Uploads().Get(ctx, c.Key)
	if err != nil || rec.Committed || rec.Subject != c.Subject {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		storage.ServeObject(w, r, p.store, c.Key)
		return
	case http.MethodPut:
	default:
		methodNotAllowed(w, "GET, PUT")
		return
	}
	if _, err := storage.StatMeta(ctx, p.store, c.Key); err == nil {
		http.Error(w, "this upload is already done", http.StatusConflict)
		return
	}
	body := http.MaxBytesReader(w, r.Body, f.upload.MaxBytes)
	head := make([]byte, 512)
	n, err := io.ReadFull(body, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		http.Error(w, "the file is too large", http.StatusRequestEntityTooLarge)
		return
	}
	head = head[:n]
	if !sniffOK(f.upload, c.Type, head) {
		http.Error(w, "the file's contents do not match its type", http.StatusUnsupportedMediaType)
		return
	}
	_, err = storage.PutWithOptions(ctx, p.store, c.Key, io.MultiReader(bytes.NewReader(head), body), storage.PutOptions{ContentType: c.Type, Visibility: f.upload.Visibility})
	if err != nil {
		p.store.Delete(context.WithoutCancel(ctx), c.Key)
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "the file is too large", http.StatusRequestEntityTooLarge)
			return
		}
		slog.ErrorContext(ctx, "admin: storing upload failed", "key", c.Key, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveFile streams a saved record's File or Image after a view check, or
// redirects to the store's signed URL when it has one.
func (p *Panel) serveFile(w http.ResponseWriter, r *http.Request, rt route, field string) {
	key, err := rt.res.fileOf(r.Context(), rt.id, field)
	if err != nil {
		httpError(w, err)
		return
	}
	if key == "" || p.store == nil {
		http.NotFound(w, r)
		return
	}
	if rf := rt.res.fieldMeta(field); rf != nil && rf.kind == kindImage && p.images != nil && r.URL.Query().Get("thumb") == "1" {
		p.serveThumb(w, r, key)
		return
	}
	if signed, err := p.store.SignedURL(r.Context(), key, 5*time.Minute); err == nil && signed != "" {
		http.Redirect(w, r, signed, http.StatusFound)
		return
	}
	if rf := rt.res.fieldMeta(field); rf != nil && rf.kind == kindFile {
		w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ReplaceAll(path.Base(key), `"`, "")+`"`)
	}
	storage.ServeObject(w, r, p.store, key)
}

func (rt *resRT[T, ID]) fileOf(ctx context.Context, rawID, field string) (string, error) {
	f, ok := rt.byName[field]
	if !ok || f.meta().upload == nil || !rt.canSee(ctx, f) {
		return "", ErrNotFound
	}
	if err := rt.p.require(ctx, rt.perm("view"), nil); err != nil {
		return "", err
	}
	_, row, err := rt.find(ctx, rawID)
	if err != nil {
		return "", err
	}
	if err := rt.p.require(ctx, rt.perm("view"), row); err != nil {
		return "", err
	}
	v, _ := f.rowValue(row)
	key, _ := v.(string)
	return key, nil
}

func (rt *resRT[T, ID]) fieldMeta(name string) *fieldMeta {
	if f, ok := rt.byName[name]; ok {
		return f.meta()
	}
	return nil
}

func (rt *resRT[T, ID]) fieldForColumn(col string) string {
	for _, f := range rt.r.fields {
		if f.meta().colName == col {
			return f.meta().name
		}
	}
	return ""
}

type uploadRef struct{ field, key string }

// errUploadLost means a save named an upload the ledger no longer holds,
// such as one a sweep claimed; the save is refused.
var errUploadLost = errors.New("admin: an upload expired before it was saved")

type lostUploads struct{ fields []string }

func (e *lostUploads) Error() string   { return errUploadLost.Error() }
func (e *lostUploads) Is(t error) bool { return t == errUploadLost }

func uploadFields(err error) []string {
	var lu *lostUploads
	if errors.As(err, &lu) {
		return lu.fields
	}
	return nil
}

// commitUploads marks the uploads a save keeps as saved, in the save's
// transaction when the ledger joins it. Any failure fails the save.
func (p *Panel) commitUploads(ctx context.Context, kept []uploadRef) error {
	led := p.stateStore().Uploads()
	lost := &lostUploads{}
	for _, u := range kept {
		err := led.Commit(ctx, u.key)
		switch {
		case isNotFound(err):
			lost.fields = append(lost.fields, u.field)
		case err != nil:
			return err
		}
	}
	if len(lost.fields) > 0 {
		return lost
	}
	return nil
}

// releaseUploads claims the replaced uploads the panel minted, in the
// save's transaction; keys the ledger never saw are left alone.
func (p *Panel) releaseUploads(ctx context.Context, replaced []string) ([]string, error) {
	led := p.stateStore().Uploads()
	var out []string
	for _, k := range replaced {
		err := led.Release(ctx, k)
		switch {
		case isNotFound(err):
		case err != nil:
			return nil, err
		default:
			out = append(out, k)
		}
	}
	return out, nil
}

// deleteReleased deletes the objects a committed save released. A failure
// leaves the claim for SweepUploads to retry.
func (p *Panel) deleteReleased(ctx context.Context, keys []string) {
	ctx = context.WithoutCancel(ctx)
	for _, k := range keys {
		if err := p.deleteClaimed(ctx, k); err != nil {
			slog.WarnContext(ctx, "admin: deleting a replaced upload failed; the next sweep retries", "key", k, "err", err)
		}
	}
}

func (p *Panel) deleteClaimed(ctx context.Context, key string) error {
	if err := p.store.Delete(ctx, key); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	return p.stateStore().Uploads().Forget(ctx, key)
}

// SweepUploads deletes files uploaded through the panel but never saved,
// begun more than olderThan ago, and the files saves replaced, and returns
// how many it deleted. Only uploads it claims from the ledger are deleted,
// so a save that commits an upload first keeps it; a failed delete is
// retried by the next sweep. Run it periodically, such as from a daily
// quiver.Every job.
func SweepUploads(ctx context.Context, p *Panel, olderThan time.Duration) (int, error) {
	if p.store == nil {
		return 0, errors.New("admin: SweepUploads needs a panel WithStorage")
	}
	recs, err := p.stateStore().Uploads().Sweep(ctx, time.Now().Add(-olderThan))
	n := 0
	errs := []error{err}
	for _, r := range recs {
		if err := p.deleteClaimed(ctx, r.Key); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

func byteSize(n int64) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return strconv.FormatInt(n>>20, 10) + " MB"
	case n >= 1<<10 && n%(1<<10) == 0:
		return strconv.FormatInt(n>>10, 10) + " KB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

func acceptText(u *Upload) string {
	names := make([]string, len(u.Accept))
	for i, t := range u.Accept {
		_, sub, _ := strings.Cut(t, "/")
		names[i] = strings.ToUpper(sub)
		if sub == "jpeg" {
			names[i] = "JPEG"
		}
	}
	return strings.Join(names, ", ")
}

func uploadBox(f *fieldMeta, fileName, preview string) views.UploadBox {
	return views.UploadBox{
		Accept: strings.Join(f.upload.Accept, ","), Hint: acceptText(f.upload) + " · up to " + byteSize(f.upload.MaxBytes),
		Image: f.kind == kindImage, FileName: fileName, Preview: preview,
	}
}
