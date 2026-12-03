package s3

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/storage"
)

const (
	metaPrefix     = "X-Amz-Meta-"
	metaSHA        = "X-Amz-Meta-Fletch-Sha256"
	metaVisibility = "X-Amz-Meta-Fletch-Visibility"
	maxDeleteBatch = 1000
	maxListKeys    = 1000
)

var (
	_ storage.Lister       = (*Store)(nil)
	_ storage.Copier       = (*Store)(nil)
	_ storage.BatchDeleter = (*Store)(nil)
	_ storage.RangeReader  = (*Store)(nil)
	_ storage.OptionPutter = (*Store)(nil)
	_ storage.MetaStatter  = (*Store)(nil)

	metaKeyRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	hostLabelRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)
)

// R2 returns a Store for a Cloudflare R2 bucket: endpoint
// https://<accountID>.r2.cloudflarestorage.com, region "auto", path style.
// opts are applied after these and may override them.
func R2(accountID, bucket string, opts ...Option) (*Store, error) {
	if !hostLabelRE.MatchString(accountID) {
		return nil, fmt.Errorf("s3: invalid R2 account ID %q", accountID)
	}
	if bucket == "" {
		return nil, errNoBucket
	}
	base := []Option{Endpoint("https://" + accountID + ".r2.cloudflarestorage.com"), Region("auto"), Bucket(bucket), PathStyle(true)}
	return New(append(base, opts...)...), nil
}

// MinIO returns a Store for a MinIO bucket at endpoint, such as
// "http://localhost:9000": region "us-east-1" unless overridden, path style.
func MinIO(endpoint, bucket string, opts ...Option) (*Store, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("s3: invalid MinIO endpoint %q", redactEndpoint(endpoint))
	}
	if bucket == "" {
		return nil, errNoBucket
	}
	base := []Option{Endpoint(endpoint), Region("us-east-1"), Bucket(bucket), PathStyle(true)}
	return New(append(base, opts...)...), nil
}

// Spaces returns a Store for a DigitalOcean Spaces bucket: endpoint
// https://<region>.digitaloceanspaces.com, signed for region.
func Spaces(region, bucket string, opts ...Option) (*Store, error) {
	if !hostLabelRE.MatchString(region) {
		return nil, fmt.Errorf("s3: invalid Spaces region %q", region)
	}
	if bucket == "" {
		return nil, errNoBucket
	}
	base := []Option{Endpoint("https://" + region + ".digitaloceanspaces.com"), Region(region), Bucket(bucket)}
	return New(append(base, opts...)...), nil
}

func validatePrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	if strings.ContainsAny(prefix, "\x00\\") || strings.HasPrefix(prefix, "/") {
		return storage.ErrInvalidKey
	}
	parts := strings.Split(strings.TrimSuffix(prefix, "/"), "/")
	for i, p := range parts {
		if p == "." || p == ".." || (p == "" && i < len(parts)-1) {
			return storage.ErrInvalidKey
		}
	}
	return nil
}

type listV2Result struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

// List returns one page of ListObjectsV2, implementing storage.Lister;
// ListAll follows every page. Keys are requested URL-encoded, so any key S3
// stores survives the XML response. The cursor is S3's continuation token. Listed objects carry size, time, and ETag; use StatMeta for the
// rest.
func (s *Store) List(ctx context.Context, prefix string, opts storage.ListOptions) (storage.ListPage, error) {
	if err := ctx.Err(); err != nil {
		return storage.ListPage{}, err
	}
	if err := validatePrefix(prefix); err != nil {
		return storage.ListPage{}, err
	}
	full := s.objectKey(prefix)
	if s.prefix != "" && prefix == "" {
		full = s.prefix + "/"
	}
	limit := opts.Limit
	if limit <= 0 || limit > maxListKeys {
		limit = maxListKeys
	}
	q := url.Values{"list-type": {"2"}, "prefix": {full}, "max-keys": {strconv.Itoa(limit)}, "encoding-type": {"url"}}
	if opts.Delimiter != "" {
		q.Set("delimiter", opts.Delimiter)
	}
	if opts.Cursor != "" {
		q.Set("continuation-token", opts.Cursor)
	}
	resp, err := s.do(ctx, http.MethodGet, "", q, nil)
	if err != nil {
		return storage.ListPage{}, err
	}
	if resp.StatusCode/100 != 2 {
		return storage.ListPage{}, readError(resp)
	}
	var res listV2Result
	err = xml.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&res)
	resp.Body.Close()
	if err != nil {
		return storage.ListPage{}, fmt.Errorf("s3: decode list: %w", err)
	}
	page := storage.ListPage{Objects: make([]storage.ObjectMeta, 0, len(res.Contents))}
	for _, c := range res.Contents {
		key, err := url.QueryUnescape(c.Key)
		if err != nil {
			return storage.ListPage{}, fmt.Errorf("s3: list key %q: %w", c.Key, err)
		}
		m := storage.ObjectMeta{Key: s.stripPrefix(key), Size: c.Size, ETag: c.ETag}
		if t, err := time.Parse(time.RFC3339, c.LastModified); err == nil {
			m.ModTime = t
		}
		page.Objects = append(page.Objects, m)
	}
	for _, p := range res.CommonPrefixes {
		prefix, err := url.QueryUnescape(p.Prefix)
		if err != nil {
			return storage.ListPage{}, fmt.Errorf("s3: list prefix %q: %w", p.Prefix, err)
		}
		page.Prefixes = append(page.Prefixes, s.stripPrefix(prefix))
	}
	if res.IsTruncated {
		if res.NextContinuationToken == "" {
			return storage.ListPage{}, errors.New("s3: truncated list without a continuation token")
		}
		page.NextCursor = res.NextContinuationToken
	}
	return page, nil
}

func (s *Store) stripPrefix(k string) string {
	if s.prefix == "" {
		return k
	}
	return strings.TrimPrefix(k, s.prefix+"/")
}

func optionHeaders(opts storage.PutOptions) (http.Header, error) {
	h := http.Header{}
	for name, v := range map[string]string{"Content-Type": opts.ContentType, "Cache-Control": opts.CacheControl, "Content-Disposition": opts.ContentDisposition} {
		if strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("s3: invalid %s", name)
		}
		if v != "" {
			h.Set(name, v)
		}
	}
	switch opts.Visibility {
	case "":
	case storage.VisibilityPublic:
		h.Set("X-Amz-Acl", "public-read")
		h.Set(metaVisibility, string(opts.Visibility))
	case storage.VisibilityPrivate:
		h.Set(metaVisibility, string(opts.Visibility))
	default:
		return nil, fmt.Errorf("s3: unknown visibility %q", opts.Visibility)
	}
	for k, v := range opts.Metadata {
		if !metaKeyRE.MatchString(k) || strings.HasPrefix(k, "fletch-") {
			return nil, fmt.Errorf("s3: metadata key %q must be lowercase letters, digits, - or _, and not start with fletch-", k)
		}
		for _, r := range v {
			if r < 0x20 || r > 0x7e {
				return nil, fmt.Errorf("s3: metadata %q must be printable ASCII", k)
			}
		}
		h.Set(metaPrefix+k, v)
	}
	return h, nil
}

// PutWithOptions uploads with Content-Type (detected when empty),
// Cache-Control, Content-Disposition, user metadata as x-amz-meta-*, and
// x-amz-acl public-read for VisibilityPublic.
func (s *Store) PutWithOptions(ctx context.Context, key string, r io.Reader, opts storage.PutOptions) (storage.ObjectMeta, error) {
	key, err := storage.ValidateKey(key)
	if err != nil {
		return storage.ObjectMeta{}, err
	}
	br := bufio.NewReaderSize(r, 4096)
	if opts.ContentType == "" {
		head, err := br.Peek(512)
		if err != nil && err != io.EOF && !errors.Is(err, bufio.ErrBufferFull) {
			return storage.ObjectMeta{}, err
		}
		opts.ContentType = storage.DetectContentType(key, head)
	}
	hdr, err := optionHeaders(opts)
	if err != nil {
		return storage.ObjectMeta{}, err
	}
	for k, v := range s.sseHeaders() {
		hdr[k] = v
	}
	res, err := s.put(ctx, key, br, hdr, true)
	if err != nil {
		return storage.ObjectMeta{}, err
	}
	m := storage.ObjectMeta{
		Key:                key,
		Size:               res.size,
		ModTime:            s.now(),
		ContentType:        opts.ContentType,
		ETag:               res.etag,
		SHA256:             res.sha,
		CacheControl:       opts.CacheControl,
		ContentDisposition: opts.ContentDisposition,
		Visibility:         opts.Visibility,
	}
	if len(opts.Metadata) > 0 {
		m.Metadata = maps.Clone(opts.Metadata)
	}
	return m, nil
}

func metaFromHeaders(key string, h http.Header) storage.ObjectMeta {
	m := storage.ObjectMeta{
		Key:                key,
		ContentType:        h.Get("Content-Type"),
		ETag:               h.Get("ETag"),
		CacheControl:       h.Get("Cache-Control"),
		ContentDisposition: h.Get("Content-Disposition"),
		SHA256:             h.Get(metaSHA),
		Visibility:         storage.Visibility(h.Get(metaVisibility)),
	}
	if t, err := http.ParseTime(h.Get("Last-Modified")); err == nil {
		m.ModTime = t
	}
	for k, vs := range h {
		name, ok := strings.CutPrefix(k, metaPrefix)
		if !ok || len(vs) == 0 || k == metaSHA || k == metaVisibility {
			continue
		}
		if m.Metadata == nil {
			m.Metadata = map[string]string{}
		}
		m.Metadata[strings.ToLower(name)] = vs[0]
	}
	return m
}

// StatMeta returns the object's metadata from a HEAD request.
func (s *Store) StatMeta(ctx context.Context, key string) (storage.ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return storage.ObjectMeta{}, err
	}
	key, err := storage.ValidateKey(key)
	if err != nil {
		return storage.ObjectMeta{}, err
	}
	resp, err := s.do(ctx, http.MethodHead, s.objectKey(key), nil, nil)
	if err != nil {
		return storage.ObjectMeta{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return storage.ObjectMeta{}, storage.ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		return storage.ObjectMeta{}, &apiError{Status: resp.StatusCode}
	}
	m := metaFromHeaders(key, resp.Header)
	m.Size = resp.ContentLength
	return m, nil
}

// OpenRange streams length bytes from offset with a Range request.
func (s *Store) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, storage.ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	key, err := storage.ValidateKey(key)
	if err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	if offset < 0 {
		return nil, storage.ObjectMeta{}, storage.ErrInvalidRange
	}
	var hdr http.Header
	if offset > 0 || length > 0 {
		rng := "bytes=" + strconv.FormatInt(offset, 10) + "-"
		if length > 0 {
			rng += strconv.FormatInt(offset+length-1, 10)
		}
		hdr = http.Header{"Range": {rng}}
	}
	resp, err := s.doHeaders(ctx, http.MethodGet, s.objectKey(key), nil, nil, hdr)
	if err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		drain(resp)
		return nil, storage.ObjectMeta{}, storage.ErrNotFound
	case http.StatusRequestedRangeNotSatisfiable:
		drain(resp)
		return nil, storage.ObjectMeta{}, storage.ErrInvalidRange
	case http.StatusPartialContent:
		m := metaFromHeaders(key, resp.Header)
		total, ok := contentRangeTotal(resp.Header.Get("Content-Range"))
		if !ok {
			drain(resp)
			return nil, storage.ObjectMeta{}, fmt.Errorf("s3: bad Content-Range %q", resp.Header.Get("Content-Range"))
		}
		m.Size = total
		return resp.Body, m, nil
	case http.StatusOK:
		m := metaFromHeaders(key, resp.Header)
		m.Size = resp.ContentLength
		if m.Size >= 0 && (offset > m.Size || (offset == m.Size && m.Size > 0)) {
			drain(resp)
			return nil, storage.ObjectMeta{}, storage.ErrInvalidRange
		}
		if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
			resp.Body.Close()
			return nil, storage.ObjectMeta{}, err
		}
		if length > 0 {
			return struct {
				io.Reader
				io.Closer
			}{io.LimitReader(resp.Body, length), resp.Body}, m, nil
		}
		return resp.Body, m, nil
	default:
		return nil, storage.ObjectMeta{}, readError(resp)
	}
}

func contentRangeTotal(v string) (int64, bool) {
	_, total, ok := strings.Cut(v, "/")
	if !ok || !strings.HasPrefix(v, "bytes ") {
		return 0, false
	}
	n, err := strconv.ParseInt(total, 10, 64)
	return n, err == nil && n >= 0
}

// Copy copies srcKey to dstKey server-side with CopyObject, keeping its
// metadata, and its public-read ACL when VisibilityPublic.
func (s *Store) Copy(ctx context.Context, srcKey, dstKey string) error {
	dstKey, err := storage.ValidateKey(dstKey)
	if err != nil {
		return err
	}
	src, err := s.StatMeta(ctx, srcKey)
	if err != nil {
		return err
	}
	if s.bucket == "" {
		return errNoBucket
	}
	hdr := http.Header{"X-Amz-Copy-Source": {escape(s.bucket+"/"+s.objectKey(src.Key), true)}}
	if src.Visibility == storage.VisibilityPublic {
		hdr.Set("X-Amz-Acl", "public-read")
	}
	for k, v := range s.sseHeaders() {
		hdr[k] = v
	}
	resp, err := s.doHeaders(ctx, http.MethodPut, s.objectKey(dstKey), nil, []byte{}, hdr)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		drain(resp)
		return storage.ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		return readError(resp)
	}
	return copyResult(resp)
}

// copyResult reads a 2xx CopyObject response. S3 may send 200 and then an
// <Error> body, or fail mid-body, so only a single well-formed
// <CopyObjectResult> with an ETag counts as copied; storage.Move deletes the
// source on success.
func copyResult(resp *http.Response) error {
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil {
		return fmt.Errorf("s3: read copy result: %w", err)
	}
	if len(b) > 1<<20 {
		return errors.New("s3: copy result too large")
	}
	var x struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
		ETag    string `xml:"ETag"`
	}
	dec := xml.NewDecoder(bytes.NewReader(b))
	var root xml.StartElement
	for {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("s3: decode copy result: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			root = t
		case xml.ProcInst, xml.Comment:
			continue
		case xml.CharData:
			if len(bytes.TrimSpace(t)) != 0 {
				return errors.New("s3: unexpected text before copy result")
			}
			continue
		default:
			return errors.New("s3: unexpected token before copy result")
		}
		break
	}
	if err := dec.DecodeElement(&x, &root); err != nil {
		return fmt.Errorf("s3: decode copy result: %w", err)
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("s3: decode copy result: %w", err)
		}
		if cd, ok := tok.(xml.CharData); !ok || len(bytes.TrimSpace(cd)) != 0 {
			return errors.New("s3: trailing data after copy result")
		}
	}
	switch {
	case x.XMLName.Local == "Error":
		return &apiError{Status: resp.StatusCode, Code: x.Code, Message: x.Message}
	case x.XMLName.Local != "CopyObjectResult":
		return fmt.Errorf("s3: unexpected copy result <%s>", x.XMLName.Local)
	case strings.Trim(strings.TrimSpace(x.ETag), `"`) == "":
		return errors.New("s3: copy result has no ETag")
	}
	return nil
}

func xmlSafe(k string) bool {
	for _, r := range k {
		if r < 0x20 || r == 0xFFFD {
			return false
		}
	}
	return true
}

// DeleteMany removes keys with DeleteObjects, 1,000 per request. Keys that
// XML cannot carry are deleted one at a time.
func (s *Store) DeleteMany(ctx context.Context, keys []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var batch []string
	for _, k := range keys {
		k, err := storage.ValidateKey(k)
		if err != nil {
			return fmt.Errorf("%w: %q", err, k)
		}
		if xmlSafe(k) {
			batch = append(batch, k)
		}
	}
	for start := 0; start < len(batch); start += maxDeleteBatch {
		if err := s.deleteBatch(ctx, batch[start:min(start+maxDeleteBatch, len(batch))]); err != nil {
			return err
		}
	}
	for _, k := range keys {
		if !xmlSafe(k) {
			if err := s.Delete(ctx, k); err != nil {
				return err
			}
		}
	}
	return nil
}

type deleteObject struct {
	Key string `xml:"Key"`
}

type deleteResult struct {
	Errors []struct {
		Key     string `xml:"Key"`
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	} `xml:"Error"`
}

func (s *Store) deleteBatch(ctx context.Context, keys []string) error {
	req := struct {
		XMLName xml.Name       `xml:"Delete"`
		Quiet   bool           `xml:"Quiet"`
		Objects []deleteObject `xml:"Object"`
	}{Quiet: true}
	for _, k := range keys {
		req.Objects = append(req.Objects, deleteObject{Key: s.objectKey(k)})
	}
	body, err := xml.Marshal(req)
	if err != nil {
		return err
	}
	sum := md5.Sum(body)
	hdr := http.Header{"Content-Md5": {base64.StdEncoding.EncodeToString(sum[:])}, "Content-Type": {"application/xml"}}
	resp, err := s.doHeaders(ctx, http.MethodPost, "", url.Values{"delete": {""}}, body, hdr)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return readError(resp)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	resp.Body.Close()
	if !strings.Contains(string(b), "<DeleteResult") {
		var x struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		}
		_ = xml.Unmarshal(b, &x)
		return &apiError{Status: resp.StatusCode, Code: x.Code, Message: x.Message}
	}
	var res deleteResult
	if err := xml.Unmarshal(b, &res); err != nil {
		return fmt.Errorf("s3: decode delete result: %w", err)
	}
	var failed []string
	for _, e := range res.Errors {
		if e.Code == "NoSuchKey" {
			continue
		}
		failed = append(failed, fmt.Sprintf("%s: %s %s", s.stripPrefix(e.Key), e.Code, e.Message))
	}
	if len(failed) > 0 {
		return fmt.Errorf("s3: %d of %d deletes failed: %s", len(failed), len(keys), strings.Join(failed, "; "))
	}
	return nil
}
