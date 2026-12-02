// Package s3 is a storage.Store for Amazon S3 and S3-compatible services such
// as Cloudflare R2 and MinIO. It signs requests with AWS Signature V4 over
// net/http and has no dependencies beyond the storage contract.
package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/storage"
)

const maxPresign = 7 * 24 * time.Hour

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
	u, err := s.target(key, q)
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
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	hash := emptySHA256
	if len(body) > 0 {
		hash = sha256Hex(body)
	}
	signRequest(req, s.accessKey, s.secretKey, s.region, hash, s.now())
	return s.client.Do(req)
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
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
}

// Put uploads the object. The reader is buffered so a failing reader never
// reaches the service and the signed payload hash is exact.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := storage.ValidateKey(key)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(&ctxReader{ctx: ctx, r: r})
	if err != nil {
		return err
	}
	if data == nil {
		data = []byte{}
	}
	resp, err := s.do(ctx, http.MethodPut, s.objectKey(key), nil, data)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return readError(resp)
	}
	drain(resp)
	return nil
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
	secs := int((ttl + time.Second - 1) / time.Second)
	return presign(http.MethodGet, u, s.accessKey, s.secretKey, s.region, secs, s.now()), nil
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

// List returns every object whose key starts with prefix, in key order.
func (s *Store) List(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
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
		q := url.Values{"list-type": {"2"}, "prefix": {full}}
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
			info := storage.ObjectInfo{Key: strings.TrimPrefix(strings.TrimPrefix(c.Key, s.prefix), "/"), Size: c.Size}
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
