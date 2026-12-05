package fletch

import (
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/storage"
)

// Limits of the Storage panel.
const (
	storageUploadLimit  = 20 << 20
	storagePreviewLimit = 64 << 10
	// maxInlineImagePreviewBytes keeps the inspector from fetching a huge
	// image just to show a thumbnail; Download still works.
	maxInlineImagePreviewBytes = 2 << 20
	storageListDefault         = 200
	storageListMax             = 1000
	storageSignDefault         = 15 * time.Minute
	storageSignMax             = 7 * 24 * time.Hour
	storageFormField           = 4 << 10
	storageFormFields          = 16
)

// storageInlineTypes are the only content types the dashboard shows inline.
// Everything else, HTML and SVG included, is sent as an attachment so an
// uploaded file can never run script on the dashboard's origin.
var storageInlineTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// storageDisks returns the app's disks, wrapping a lone WithStorage store in
// a one-disk manager.
func (d *dashboard) storageDisks() *storage.Manager {
	if m := d.app.StorageManager(); m != nil {
		return m
	}
	return storage.NewManager("default", d.app.Storage())
}

// storageDisk resolves ?disk= (empty is the default disk), writing the
// error response itself when it cannot.
func (d *dashboard) storageDisk(w http.ResponseWriter, name string) (storage.Store, string, bool) {
	m := d.storageDisks()
	if name == "" {
		name = m.DefaultName()
	}
	s, err := m.Disk(name)
	if err != nil {
		storageError(w, err)
		return nil, "", false
	}
	return s, name, true
}

func storageError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrNotFound), errors.Is(err, storage.ErrUnknownDisk):
		dashError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, storage.ErrInvalidKey), errors.Is(err, storage.ErrInvalidRange):
		dashError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, storage.ErrUnsupported):
		dashError(w, http.StatusNotImplemented, err.Error())
	default:
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			dashError(w, http.StatusRequestEntityTooLarge, "upload exceeds the dashboard's "+strconv.Itoa(storageUploadLimit>>20)+" MiB limit")
			return
		}
		dashError(w, http.StatusInternalServerError, err.Error())
	}
}

type storageDiskView struct {
	Name         string            `json:"name"`
	Default      bool              `json:"default"`
	Provider     string            `json:"provider"`
	Capabilities []string          `json:"capabilities"`
	Settings     map[string]string `json:"settings"`
	CanSign      bool              `json:"can_sign"`
}

func canSign(s storage.Store) bool {
	if _, ok := s.(storage.UploadSigner); ok {
		return true
	}
	return s.Describe().Provider == "storage.signed"
}

// storageDisksList answers GET /api/storage/disks.
func (d *dashboard) storageDisksList(w http.ResponseWriter, _ *http.Request) {
	desc := d.storageDisks().DescribeManager()
	out := make([]storageDiskView, 0, len(desc.Disks))
	for _, dd := range desc.Disks {
		v := storageDiskView{
			Name: dd.Name, Default: dd.Default, Provider: dd.Description.Provider,
			Capabilities: nonNil(dd.Capabilities), Settings: redactSettings(dd.Description.Settings),
		}
		if v.Settings == nil {
			v.Settings = map[string]string{}
		}
		if s, err := d.storageDisks().Disk(dd.Name); err == nil {
			v.CanSign = canSign(s)
		}
		out = append(out, v)
	}
	writeDashJSON(w, http.StatusOK, map[string]any{"default": desc.Default, "disks": out})
}

// storageObjects answers GET /api/storage/objects.
func (d *dashboard) storageObjects(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	s, name, ok := d.storageDisk(w, qs.Get("disk"))
	if !ok {
		return
	}
	limit := storageListDefault
	if v := qs.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			dashError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, storageListMax)
	}
	delimiter := "/"
	if _, set := qs["delimiter"]; set {
		delimiter = qs.Get("delimiter")
	}
	prefix := qs.Get("prefix")
	page, err := storage.List(r.Context(), s, prefix, storage.ListOptions{Delimiter: delimiter, Cursor: qs.Get("cursor"), Limit: limit})
	if err != nil {
		storageError(w, err)
		return
	}
	if page.Objects == nil {
		page.Objects = []storage.ObjectMeta{}
	}
	if page.Prefixes == nil {
		page.Prefixes = []string{}
	}
	writeDashJSON(w, http.StatusOK, map[string]any{
		"disk": name, "prefix": prefix, "delimiter": delimiter,
		"objects": page.Objects, "prefixes": page.Prefixes, "next_cursor": page.NextCursor,
	})
}

func baseMediaType(ct string) string {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mt = strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))
	}
	return mt
}

func storageInline(ct string) bool {
	mt := baseMediaType(ct)
	for _, t := range storageInlineTypes {
		if mt == t {
			return true
		}
	}
	return false
}

// storageTextual reports whether a type is shown as text in the inspector.
func storageTextual(ct string) bool {
	mt := baseMediaType(ct)
	switch {
	case strings.HasPrefix(mt, "text/"), strings.HasSuffix(mt, "+xml"), strings.HasSuffix(mt, "+json"):
		return true
	}
	switch mt {
	case "application/json", "application/xml", "application/javascript", "application/x-yaml", "application/yaml",
		"application/toml", "application/x-sh", "application/sql", "image/svg+xml":
		return true
	}
	return false
}

// storageObject answers GET /api/storage/object: metadata and a bounded
// preview, or with raw=1 the bytes under headers that keep them inert.
func (d *dashboard) storageObject(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	s, name, ok := d.storageDisk(w, qs.Get("disk"))
	if !ok {
		return
	}
	key, err := storage.ValidateKey(qs.Get("key"))
	if err != nil {
		storageError(w, err)
		return
	}
	meta, err := storage.StatMeta(r.Context(), s, key)
	if err != nil {
		storageError(w, err)
		return
	}
	if meta.Key == "" {
		meta.Key = key
	}
	if qs.Get("raw") == "1" {
		d.storageRaw(w, r, s, meta)
		return
	}
	out := map[string]any{"disk": name, "meta": meta, "preview_kind": "binary"}
	switch {
	case storageInline(meta.ContentType) && (meta.Size < 0 || meta.Size > maxInlineImagePreviewBytes):
		out["preview_kind"] = "image_too_large"
		out["preview_truncated"] = true
	case storageInline(meta.ContentType):
		out["preview_kind"] = "image"
	case storageTextual(meta.ContentType):
		rc, _, err := storage.OpenRange(r.Context(), s, key, 0, storagePreviewLimit+1)
		if err != nil {
			storageError(w, err)
			return
		}
		b, err := io.ReadAll(io.LimitReader(rc, storagePreviewLimit+1))
		rc.Close()
		if err != nil {
			storageError(w, err)
			return
		}
		truncated := len(b) > storagePreviewLimit
		if truncated {
			b = b[:storagePreviewLimit]
		}
		out["preview_kind"] = "text"
		out["preview"] = strings.ToValidUTF8(string(b), "�")
		out["preview_truncated"] = truncated
	}
	writeDashJSON(w, http.StatusOK, out)
}

func (d *dashboard) storageRaw(w http.ResponseWriter, r *http.Request, s storage.Store, meta storage.ObjectMeta) {
	rc, err := s.Open(r.Context(), meta.Key)
	if err != nil {
		storageError(w, err)
		return
	}
	defer rc.Close()
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	if storageInline(meta.ContentType) {
		h.Set("Content-Type", baseMediaType(meta.ContentType))
		h.Set("Content-Disposition", "inline")
	} else {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(meta.Key)}))
	}
	h.Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func parseVisibility(v string) (storage.Visibility, bool) {
	switch v {
	case "":
		return "", true
	case string(storage.VisibilityPublic), string(storage.VisibilityPrivate):
		return storage.Visibility(v), true
	}
	return "", false
}

// storageUpload answers POST /api/storage/upload. The body is multipart
// (text fields disk, key, content_type, and visibility before the file
// field "file") or the raw object with those as query parameters. At most
// 20 MiB.
func (d *dashboard) storageUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, storageUploadLimit+(64<<10))
	params := map[string]string{}
	for _, k := range []string{"disk", "key", "content_type", "visibility"} {
		params[k] = r.URL.Query().Get(k)
	}
	var body io.Reader = r.Body
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "multipart/form-data" {
		mr, err := r.MultipartReader()
		if err != nil {
			dashError(w, http.StatusBadRequest, "bad multipart body: "+err.Error())
			return
		}
		part, err := readUploadFields(mr, params)
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				storageError(w, err)
				return
			}
			dashError(w, http.StatusBadRequest, err.Error())
			return
		}
		body = part
		if params["content_type"] == "" {
			params["content_type"] = part.Header.Get("Content-Type")
		}
	} else if params["content_type"] == "" {
		params["content_type"] = r.Header.Get("Content-Type")
	}
	s, name, ok := d.storageDisk(w, params["disk"])
	if !ok {
		return
	}
	key, err := storage.ValidateKey(params["key"])
	if err != nil {
		storageError(w, err)
		return
	}
	vis, ok := parseVisibility(params["visibility"])
	if !ok {
		dashError(w, http.StatusBadRequest, "visibility must be public or private")
		return
	}
	ct := params["content_type"]
	if strings.ContainsAny(ct, "\r\n") {
		dashError(w, http.StatusBadRequest, "invalid content_type")
		return
	}
	if mt := baseMediaType(ct); mt == "application/x-www-form-urlencoded" || mt == "multipart/form-data" {
		ct = ""
	}
	g := &uploadLimit{r: body, max: storageUploadLimit}
	meta, err := storage.PutWithOptions(r.Context(), s, key, g, storage.PutOptions{ContentType: ct, Visibility: vis})
	if g.over {
		dashError(w, http.StatusRequestEntityTooLarge, "upload exceeds the dashboard's "+strconv.Itoa(storageUploadLimit>>20)+" MiB limit")
		return
	}
	if err != nil {
		storageError(w, err)
		return
	}
	writeDashJSON(w, http.StatusCreated, map[string]any{"disk": name, "meta": meta})
}

// readUploadFields reads the text fields up to the "file" part into
// params and returns that part.
func readUploadFields(mr *multipart.Reader, params map[string]string) (*multipart.Part, error) {
	for n := 0; ; n++ {
		part, err := mr.NextPart()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errors.New("missing file field; send the text fields first and the file last")
			}
			return nil, err
		}
		field := part.FormName()
		if field == "file" {
			return part, nil
		}
		if n >= storageFormFields {
			return nil, errors.New("too many form fields")
		}
		b, err := io.ReadAll(io.LimitReader(part, storageFormField+1))
		if err != nil || len(b) > storageFormField {
			return nil, errors.New("form field too large")
		}
		if _, known := params[field]; known && params[field] == "" {
			params[field] = string(b)
		}
	}
}

// uploadLimit fails the read once more than max bytes pass.
type uploadLimit struct {
	r    io.Reader
	max  int64
	n    int64
	over bool
}

func (u *uploadLimit) Read(p []byte) (int, error) {
	n, err := u.r.Read(p)
	u.n += int64(n)
	if u.n > u.max {
		u.over = true
		return 0, errors.New("upload too large")
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		u.over = true
	}
	return n, err
}

type storageSignRequest struct {
	Disk        string `json:"disk"`
	Key         string `json:"key"`
	TTLSeconds  int64  `json:"ttl_seconds"`
	Method      string `json:"method"`
	ContentType string `json:"content_type"`
	MaxSize     int64  `json:"max_size"`
}

// storageSign answers POST /api/storage/sign with a time-limited URL.
func (d *dashboard) storageSign(w http.ResponseWriter, r *http.Request) {
	var req storageSignRequest
	if !readDashJSON(w, r, &req) {
		return
	}
	s, name, ok := d.storageDisk(w, req.Disk)
	if !ok {
		return
	}
	key, err := storage.ValidateKey(req.Key)
	if err != nil {
		storageError(w, err)
		return
	}
	ttl := storageSignDefault
	if req.TTLSeconds < 0 {
		dashError(w, http.StatusBadRequest, "ttl_seconds must be positive")
		return
	}
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	if ttl > storageSignMax {
		dashError(w, http.StatusBadRequest, "ttl_seconds must be at most "+strconv.Itoa(int(storageSignMax/time.Second)))
		return
	}
	out := map[string]any{"disk": name, "key": key, "ttl_seconds": int64(ttl / time.Second)}
	switch method := strings.ToUpper(req.Method); method {
	case "", http.MethodGet:
		if _, err := s.Stat(r.Context(), key); err != nil {
			storageError(w, err)
			return
		}
		u, err := s.SignedURL(r.Context(), key, ttl)
		if err != nil {
			if errors.Is(err, storage.ErrUnsupported) {
				dashError(w, http.StatusBadRequest, "disk "+name+" ("+s.Describe().Provider+") does not support signed URLs; wrap it in storage.SignedDisk")
				return
			}
			storageError(w, err)
			return
		}
		out["method"], out["url"] = http.MethodGet, d.absoluteStorageURL(u)
	case http.MethodPut:
		up, ok := s.(storage.UploadSigner)
		if !ok {
			dashError(w, http.StatusBadRequest, "disk "+name+" ("+s.Describe().Provider+") does not support signed uploads")
			return
		}
		if req.MaxSize < 0 || strings.ContainsAny(req.ContentType, "\r\n") {
			dashError(w, http.StatusBadRequest, "invalid max_size or content_type")
			return
		}
		pu, err := up.PresignPut(r.Context(), key, storage.UploadSignOptions{Expires: ttl, ContentType: req.ContentType, MaxSize: req.MaxSize})
		if err != nil {
			storageError(w, err)
			return
		}
		out["method"], out["url"], out["headers"] = http.MethodPut, d.absoluteStorageURL(pu.URL), pu.Headers
	default:
		dashError(w, http.StatusBadRequest, "method must be GET or PUT")
		return
	}
	writeDashJSON(w, http.StatusOK, out)
}

// absoluteStorageURL points a path-only signed URL at the app, not at the
// dashboard that happens to display it.
func (d *dashboard) absoluteStorageURL(u string) string {
	if strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "//") && d.appURL != "" {
		return strings.TrimRight(d.appURL, "/") + u
	}
	return u
}

// storageDelete answers DELETE /api/storage/object.
func (d *dashboard) storageDelete(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	s, name, ok := d.storageDisk(w, qs.Get("disk"))
	if !ok {
		return
	}
	key, err := storage.ValidateKey(qs.Get("key"))
	if err != nil {
		storageError(w, err)
		return
	}
	if _, err := s.Stat(r.Context(), key); err != nil {
		storageError(w, err)
		return
	}
	if err := s.Delete(r.Context(), key); err != nil {
		storageError(w, err)
		return
	}
	writeDashJSON(w, http.StatusOK, map[string]any{"ok": true, "disk": name, "key": key})
}
