// Package s3 is a storage.Store for Amazon S3 and S3-compatible services such
// as Cloudflare R2 and MinIO. It signs requests with AWS Signature V4 over
// net/http and has no dependencies beyond the storage contract.
package s3

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/storage"
)

const (
	maxPresign      = 7 * 24 * time.Hour
	defaultPartSize = 8 << 20
	maxParts        = 10000
)

var errNoBucket = errors.New("s3: bucket is not configured")

func itoa(n int) string { return strconv.Itoa(n) }

// Option configures a Store.
type Option func(*Store)

// Bucket sets the bucket name.
func Bucket(name string) Option { return func(s *Store) { s.bucket = name } }

// Endpoint sets a custom service URL, such as an R2 or MinIO endpoint.
func Endpoint(u string) Option { return func(s *Store) { s.endpoint = strings.TrimRight(u, "/") } }

// Region sets the signing region. It defaults to "auto" for R2 endpoints and
// "us-east-1" otherwise.
func Region(r string) Option { return func(s *Store) { s.region = r } }

// Credentials sets the access key ID and secret access key.
func Credentials(accessKey, secretKey string) Option {
	return func(s *Store) { s.accessKey, s.secretKey = accessKey, secretKey }
}

// SessionToken sets the session token that goes with temporary Credentials.
func SessionToken(token string) Option { return func(s *Store) { s.sessionToken = token } }

// WithCredentialsProvider sets where credentials come from, replacing
// Credentials. Without either option the Store uses DefaultCredentials:
// environment variables, ECS task role, then EC2 instance profile.
func WithCredentialsProvider(p CredentialsProvider) Option {
	return func(s *Store) { s.provider = p }
}

// WithSSEKMS encrypts uploaded objects with the KMS key (an ID, alias, or
// ARN) by sending x-amz-server-side-encryption: aws:kms.
func WithSSEKMS(keyID string) Option { return func(s *Store) { s.kmsKeyID = keyID } }

// PartSize sets the size of each part of a multipart upload and the largest
// object Put sends in a single request. Default 8 MiB. Amazon S3 rejects
// parts smaller than 5 MiB except the last.
func PartSize(n int64) Option { return func(s *Store) { s.partSize = n } }

// PathStyle selects path-style (host/bucket/key) or virtual-host-style
// (bucket.host/key) addressing. Custom endpoints default to path style.
func PathStyle(on bool) Option { return func(s *Store) { s.pathStyle = &on } }

// Prefix places every key under prefix/ in the bucket.
func Prefix(p string) Option { return func(s *Store) { s.prefix = strings.Trim(p, "/") } }

// HTTPClient sets the client used for requests.
func HTTPClient(c *http.Client) Option { return func(s *Store) { s.client = c } }

// Store is an S3-compatible storage.Store.
type Store struct {
	bucket, endpoint, region string
	accessKey, secretKey     string
	sessionToken, kmsKeyID   string
	provider                 CredentialsProvider
	partSize                 int64
	prefix                   string
	pathStyle                *bool
	client                   *http.Client
	now                      func() time.Time
}

var _ storage.Store = (*Store)(nil)

// New returns a Store. It does no I/O.
func New(opts ...Option) *Store {
	s := &Store{now: time.Now}
	for _, o := range opts {
		o(s)
	}
	if s.client == nil {
		s.client = &http.Client{Timeout: 5 * time.Minute}
	}
	if s.provider == nil {
		if s.accessKey != "" || s.secretKey != "" {
			s.provider = StaticCredentials(s.accessKey, s.secretKey, s.sessionToken)
		} else {
			s.provider = CachedCredentials(DefaultCredentials())
		}
	}
	if s.partSize <= 0 {
		s.partSize = defaultPartSize
	}
	if s.region == "" {
		s.region = "us-east-1"
		if strings.Contains(s.endpoint, "r2.cloudflarestorage.com") {
			s.region = "auto"
		}
	}
	return s
}

func (s *Store) usePathStyle() bool {
	if s.pathStyle != nil {
		return *s.pathStyle
	}
	return s.endpoint != ""
}

func (s *Store) objectKey(key string) string {
	if s.prefix == "" {
		return key
	}
	return s.prefix + "/" + key
}

func (s *Store) target(key string, q url.Values) (*url.URL, error) {
	if s.bucket == "" {
		return nil, errNoBucket
	}
	base := s.endpoint
	if base == "" {
		base = "https://s3." + s.region + ".amazonaws.com"
		if s.region == "us-east-1" {
			base = "https://s3.amazonaws.com"
		}
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("s3: bad endpoint: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("s3: bad endpoint %q", base)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("s3: endpoint %q must not include a query string or fragment", redactEndpoint(base))
	}
	basePath := strings.TrimRight(u.EscapedPath(), "/")
	var path string
	if s.usePathStyle() {
		path = "/" + s.bucket
		if key != "" {
			path += "/" + key
		}
	} else {
		u.Host = s.bucket + "." + u.Host
		path = "/" + key
	}
	u.RawPath = basePath + escape(path, true)
	u.Path, _ = url.PathUnescape(u.RawPath)
	if q != nil {
		u.RawQuery = canonicalQuery(q)
	}
	return u, nil
}

func (s *Store) do(ctx context.Context, method, key string, q url.Values, body []byte) (*http.Response, error) {
	return s.doHeaders(ctx, method, key, q, body, nil)
}

func (s *Store) doHeaders(ctx context.Context, method, key string, q url.Values, body []byte, hdr http.Header) (*http.Response, error) {
	u, err := s.target(key, q)
	if err != nil {
		return nil, err
	}
	cred, err := s.provider.Retrieve(ctx)
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	hash := emptySHA256
	if len(body) > 0 {
		hash = sha256Hex(body)
	}
	signRequest(req, cred, s.region, hash, s.now())
	return s.client.Do(req)
}

func (s *Store) sseHeaders() http.Header {
	if s.kmsKeyID == "" {
		return nil
	}
	return http.Header{
		"X-Amz-Server-Side-Encryption":                {"aws:kms"},
		"X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id": {s.kmsKeyID},
	}
}

type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("s3: %d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("s3: unexpected status %d", e.Status)
}

func readError(resp *http.Response) error {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &apiError{Status: resp.StatusCode}
	var x struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(b, &x) == nil {
		e.Code, e.Message = x.Code, x.Message
	}
	return e
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
}

// Put uploads the object. Objects up to the part size go in one request;
// larger ones stream through an S3 multipart upload, holding at most one
// part in memory. A failing reader aborts the upload and nothing is stored.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	_, err := s.put(ctx, key, r, s.sseHeaders(), false)
	return err
}

type putResult struct {
	size int64
	sha  string
	etag string
}

// put uploads r with extra headers. With tagSHA, a single-request upload
// also records the SHA-256 in x-amz-meta-fletch-sha256.
func (s *Store) put(ctx context.Context, key string, r io.Reader, hdr http.Header, tagSHA bool) (putResult, error) {
	if err := ctx.Err(); err != nil {
		return putResult{}, err
	}
	key, err := storage.ValidateKey(key)
	if err != nil {
		return putResult{}, err
	}
	hr := &hashReader{r: &ctxReader{ctx: ctx, r: r}, h: sha256.New()}
	br := bufio.NewReaderSize(hr, 4096)
	first, last, err := readPart(br, s.partSize)
	if err != nil {
		return putResult{}, err
	}
	full := s.objectKey(key)
	if last {
		if tagSHA {
			hdr = hdr.Clone()
			if hdr == nil {
				hdr = http.Header{}
			}
			hdr.Set(metaSHA, hr.sum())
		}
		resp, err := s.doHeaders(ctx, http.MethodPut, full, nil, first, hdr)
		if err != nil {
			return putResult{}, err
		}
		if resp.StatusCode/100 != 2 {
			return putResult{}, readError(resp)
		}
		etag := resp.Header.Get("ETag")
		drain(resp)
		return putResult{size: hr.n, sha: hr.sum(), etag: etag}, nil
	}
	etag, err := s.multipart(ctx, full, br, first, hdr)
	if err != nil {
		return putResult{}, err
	}
	return putResult{size: hr.n, sha: hr.sum(), etag: etag}, nil
}

type hashReader struct {
	r io.Reader
	h hash.Hash
	n int64
}

func (c *hashReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.h.Write(p[:n])
	c.n += int64(n)
	return n, err
}

func (c *hashReader) sum() string { return hex.EncodeToString(c.h.Sum(nil)) }

// readPart reads up to size bytes. last reports that the stream ended with
// this part, which is never nil.
func readPart(br *bufio.Reader, size int64) (part []byte, last bool, err error) {
	buf := make([]byte, size)
	n, err := io.ReadFull(br, buf)
	switch err {
	case nil:
		if _, perr := br.Peek(1); perr == io.EOF {
			return buf[:n], true, nil
		} else if perr != nil {
			return nil, false, perr
		}
		return buf[:n], false, nil
	case io.EOF, io.ErrUnexpectedEOF:
		return buf[:n], true, nil
	default:
		return nil, false, err
	}
}

type completePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

func (s *Store) multipart(ctx context.Context, key string, br *bufio.Reader, first []byte, hdr http.Header) (etag string, err error) {
	resp, err := s.doHeaders(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, []byte{}, hdr)
	if err != nil {
		return "", err
	}
	if resp.StatusCode/100 != 2 {
		return "", readError(resp)
	}
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	err = xml.NewDecoder(resp.Body).Decode(&init)
	resp.Body.Close()
	if err != nil || init.UploadID == "" {
		return "", fmt.Errorf("s3: decode multipart upload id: %v", err)
	}
	defer func() {
		if err != nil {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if r, aerr := s.do(actx, http.MethodDelete, key, url.Values{"uploadId": {init.UploadID}}, nil); aerr == nil {
				drain(r)
			}
		}
	}()
	var parts []completePart
	part, last := first, false
	for n := 1; ; n++ {
		if n > maxParts {
			return "", fmt.Errorf("s3: object exceeds %d parts; raise PartSize", maxParts)
		}
		resp, err := s.do(ctx, http.MethodPut, key, url.Values{"partNumber": {itoa(n)}, "uploadId": {init.UploadID}}, part)
		if err != nil {
			return "", err
		}
		if resp.StatusCode/100 != 2 {
			return "", readError(resp)
		}
		etag := resp.Header.Get("ETag")
		drain(resp)
		parts = append(parts, completePart{PartNumber: n, ETag: etag})
		if last {
			break
		}
		if part, last, err = readPart(br, s.partSize); err != nil {
			return "", err
		}
	}
	body, err := xml.Marshal(struct {
		XMLName xml.Name       `xml:"CompleteMultipartUpload"`
		Parts   []completePart `xml:"Part"`
	}{Parts: parts})
	if err != nil {
		return "", err
	}
	resp, err = s.do(ctx, http.MethodPost, key, url.Values{"uploadId": {init.UploadID}}, body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode/100 != 2 {
		return "", readError(resp)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if bytes.Contains(b, []byte("<Error>")) {
		e := &apiError{Status: resp.StatusCode}
		var x struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		}
		_ = xml.Unmarshal(b, &x)
		e.Code, e.Message = x.Code, x.Message
		return "", e
	}
	var done struct {
		ETag string `xml:"ETag"`
	}
	_ = xml.Unmarshal(b, &done)
	return done.ETag, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Open streams the object.
func (s *Store) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := storage.ValidateKey(key)
	if err != nil {
		return nil, err
	}
	resp, err := s.do(ctx, http.MethodGet, s.objectKey(key), nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		drain(resp)
		return nil, storage.ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		return nil, readError(resp)
	}
	return resp.Body, nil
}

// Stat returns object metadata from a HEAD request.
func (s *Store) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return storage.ObjectInfo{}, err
	}
	key, err := storage.ValidateKey(key)
	if err != nil {
		return storage.ObjectInfo{}, err
	}
	resp, err := s.do(ctx, http.MethodHead, s.objectKey(key), nil, nil)
	if err != nil {
		return storage.ObjectInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return storage.ObjectInfo{}, storage.ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		return storage.ObjectInfo{}, &apiError{Status: resp.StatusCode}
	}
	info := storage.ObjectInfo{Key: key, Size: resp.ContentLength}
	if t, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		info.ModTime = t
	}
	return info, nil
}

// Delete removes the object. A missing key is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := storage.ValidateKey(key)
	if err != nil {
		return err
	}
	resp, err := s.do(ctx, http.MethodDelete, s.objectKey(key), nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return readError(resp)
	}
	drain(resp)
	return nil
}

// SignedURL returns a presigned GET URL valid for ttl, at most seven days.
func (s *Store) SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key, err := storage.ValidateKey(key)
	if err != nil {
		return "", err
	}
	if ttl <= 0 || ttl > maxPresign {
		return "", fmt.Errorf("s3: ttl must be between 1s and %s", maxPresign)
	}
	u, err := s.target(s.objectKey(key), nil)
	if err != nil {
		return "", err
	}
	cred, err := s.provider.Retrieve(ctx)
	if err != nil {
		return "", err
	}
	secs := int((ttl + time.Second - 1) / time.Second)
	return presign(http.MethodGet, u, cred, s.region, secs, s.now(), nil), nil
}

type listResult struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
}

// ListAll returns every object whose key starts with prefix, in key order,
// following every page. Use List for one page at a time.
func (s *Store) ListAll(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	full := s.objectKey(prefix)
	if s.prefix != "" && prefix == "" {
		full = s.prefix + "/"
	}
	var out []storage.ObjectInfo
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {full}, "encoding-type": {"url"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.do(ctx, http.MethodGet, "", q, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode/100 != 2 {
			return nil, readError(resp)
		}
		var res listResult
		err = xml.NewDecoder(resp.Body).Decode(&res)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("s3: decode list: %w", err)
		}
		for _, c := range res.Contents {
			key, err := url.QueryUnescape(c.Key)
			if err != nil {
				return nil, fmt.Errorf("s3: list key %q: %w", c.Key, err)
			}
			info := storage.ObjectInfo{Key: strings.TrimPrefix(strings.TrimPrefix(key, s.prefix), "/"), Size: c.Size}
			if t, err := time.Parse(time.RFC3339, c.LastModified); err == nil {
				info.ModTime = t
			}
			out = append(out, info)
		}
		if !res.IsTruncated || res.NextContinuationToken == "" {
			return out, nil
		}
		token = res.NextContinuationToken
	}
}

// Describe reports the configuration with credentials redacted.
func (s *Store) Describe() storage.Description {
	set := map[string]string{
		"bucket":     s.bucket,
		"region":     s.region,
		"path_style": strconv.FormatBool(s.usePathStyle()),
		"access_key": "",
		"secret_key": "",
	}
	if s.endpoint != "" {
		set["endpoint"] = redactEndpoint(s.endpoint)
	}
	if s.prefix != "" {
		set["prefix"] = s.prefix
	}
	if s.accessKey != "" {
		set["access_key"] = storage.Redacted
	}
	if s.secretKey != "" {
		set["secret_key"] = storage.Redacted
	}
	if s.sessionToken != "" {
		set["session_token"] = storage.Redacted
	}
	if s.kmsKeyID != "" {
		set["sse"] = "aws:kms"
	}
	return storage.Description{Provider: "storage.s3", Settings: set}
}

func redactEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return "[redacted]"
	}
	clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	return clean.String()
}
