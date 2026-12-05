package s3

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/storage"
)

type mpServer struct {
	*fakeS3
	mu        sync.Mutex
	created   []http.Header
	parts     map[string][]byte
	sizes     []int
	puts      []http.Header
	aborted   int
	assembled []byte
	failPart  int
}

func newMPServer(t *testing.T) *mpServer {
	t.Helper()

	m := &mpServer{parts: map[string][]byte{}}
	m.fakeS3 = &fakeS3{t: t, bucket: "bkt", objects: map[string]object{}, region: "us-east-1"}
	m.fakeS3.srv = httptest.NewServer(m)
	t.Cleanup(m.fakeS3.srv.Close)
	return m
}

func (m *mpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	_, isUploads := q["uploads"]
	if isUploads || q.Get("uploadId") != "" {
		if err := m.verify(r); err != nil {
			m.t.Errorf("verify: %v", err)
			writeErr(w, 403, "SignatureDoesNotMatch", err.Error())
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && isUploads:
			m.created = append(m.created, r.Header.Clone())
			fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut:
			n, _ := strconv.Atoi(q.Get("partNumber"))
			if m.failPart == n {
				writeErr(w, 500, "InternalError", "boom")
				return
			}
			b, _ := io.ReadAll(r.Body)
			m.sizes = append(m.sizes, len(b))
			m.parts[strconv.Itoa(n)] = b
			w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, n))
		case r.Method == http.MethodPost:
			var c struct {
				Parts []completePart `xml:"Part"`
			}
			b, _ := io.ReadAll(r.Body)
			if err := xml.Unmarshal(b, &c); err != nil {
				m.t.Errorf("complete body: %v", err)
			}
			for i, p := range c.Parts {
				if p.PartNumber != i+1 || p.ETag != fmt.Sprintf(`"etag-%d"`, i+1) {
					m.t.Errorf("part %d = %+v", i, p)
				}
				m.assembled = append(m.assembled, m.parts[strconv.Itoa(p.PartNumber)]...)
			}
			m.fakeS3.mu.Lock()
			m.fakeS3.objects["big"] = object{data: m.assembled}
			m.fakeS3.mu.Unlock()
			fmt.Fprint(w, `<CompleteMultipartUploadResult><Key>big</Key></CompleteMultipartUploadResult>`)
		case r.Method == http.MethodDelete:
			m.aborted++
			w.WriteHeader(204)
		}
		return
	}
	if r.Method == http.MethodPut {
		m.mu.Lock()
		m.puts = append(m.puts, r.Header.Clone())
		m.mu.Unlock()
	}
	m.fakeS3.ServeHTTP(w, r)
}

func (m *mpServer) store(opts ...Option) *Store {
	base := []Option{Bucket("bkt"), Endpoint(m.fakeS3.srv.URL), Credentials(testAccess, testSecret), HTTPClient(m.fakeS3.srv.Client())}
	return New(append(base, opts...)...)
}

func TestPutStreamsLargeObjectsAsMultipart(t *testing.T) {
	m := newMPServer(t)
	s := m.store(PartSize(10))
	data := []byte(strings.Repeat("0123456789", 2) + "abcde")
	if err := s.Put(context.Background(), "big", bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(m.sizes) != "[10 10 5]" {
		t.Fatalf("part sizes = %v", m.sizes)
	}
	if !bytes.Equal(m.assembled, data) {
		t.Fatalf("assembled %q", m.assembled)
	}
	if m.aborted != 0 {
		t.Fatal("completed upload was aborted")
	}
}

func TestPutAtPartSizeIsSingleRequest(t *testing.T) {
	m := newMPServer(t)
	s := m.store(PartSize(10))
	if err := s.Put(context.Background(), "k", strings.NewReader("0123456789")); err != nil {
		t.Fatal(err)
	}
	if len(m.created) != 0 || len(m.puts) != 1 {
		t.Fatalf("created=%d puts=%d", len(m.created), len(m.puts))
	}
	if err := s.Put(context.Background(), "empty", strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
}

func TestPutMultipartExactMultipleOfPartSize(t *testing.T) {
	m := newMPServer(t)
	s := m.store(PartSize(5))
	if err := s.Put(context.Background(), "big", strings.NewReader("aaaaabbbbb")); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(m.sizes) != "[5 5]" || string(m.assembled) != "aaaaabbbbb" {
		t.Fatalf("sizes %v assembled %q", m.sizes, m.assembled)
	}
}

type failAfter struct {
	n   int
	err error
}

func (f *failAfter) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, f.err
	}
	n := min(len(p), f.n)
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	f.n -= n
	return n, nil
}

func TestPutAbortsMultipartOnReaderOrServerFailure(t *testing.T) {
	m := newMPServer(t)
	s := m.store(PartSize(10))
	boom := errors.New("reader broke")
	if err := s.Put(context.Background(), "big", &failAfter{n: 25, err: boom}); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if m.aborted != 1 {
		t.Fatalf("aborted = %d", m.aborted)
	}
	m.failPart = 2
	var ae *apiError
	if err := s.Put(context.Background(), "big", strings.NewReader(strings.Repeat("y", 30))); !errors.As(err, &ae) || ae.Status != 500 {
		t.Fatalf("err = %v", err)
	}
	if m.aborted != 2 {
		t.Fatalf("aborted = %d", m.aborted)
	}
}

func TestSSEKMSOnPutAndMultipart(t *testing.T) {
	m := newMPServer(t)
	s := m.store(PartSize(10), WithSSEKMS("alias/app"))
	if err := s.Put(context.Background(), "small", strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}
	h := m.puts[0]
	if h.Get("X-Amz-Server-Side-Encryption") != "aws:kms" || h.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id") != "alias/app" {
		t.Fatalf("put headers: %v", h)
	}
	if !strings.Contains(h.Get("Authorization"), "x-amz-server-side-encryption;") {
		t.Fatalf("SSE headers are not signed: %s", h.Get("Authorization"))
	}
	if err := s.Put(context.Background(), "big", strings.NewReader(strings.Repeat("z", 15))); err != nil {
		t.Fatal(err)
	}
	if len(m.created) != 1 || m.created[0].Get("X-Amz-Server-Side-Encryption") != "aws:kms" {
		t.Fatalf("create headers: %v", m.created)
	}
	if got := s.Describe().Settings["sse"]; got != "aws:kms" {
		t.Fatalf("describe sse = %q", got)
	}
}

func TestSessionTokenSignedAndPresigned(t *testing.T) {
	m := newMPServer(t)
	s := m.store(SessionToken("tok-123"))
	if err := s.Put(context.Background(), "k", strings.NewReader("v")); err != nil {
		t.Fatal(err)
	}
	h := m.puts[0]
	if h.Get("X-Amz-Security-Token") != "tok-123" || !strings.Contains(h.Get("Authorization"), "x-amz-security-token") {
		t.Fatalf("headers: %v", h)
	}
	raw, err := s.SignedURL(context.Background(), "k", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	if u.Query().Get("X-Amz-Security-Token") != "tok-123" {
		t.Fatalf("presigned URL lacks token: %s", raw)
	}
	resp, err := m.fakeS3.srv.Client().Get(raw)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestProviderCredentialsUsedPerRequest(t *testing.T) {
	m := newMPServer(t)
	calls := 0
	p := CredentialsProviderFunc(func(context.Context) (AWSCredentials, error) {
		calls++
		return AWSCredentials{AccessKeyID: testAccess, SecretAccessKey: testSecret, SessionToken: "t" + strconv.Itoa(calls)}, nil
	})
	s := New(Bucket("bkt"), Endpoint(m.fakeS3.srv.URL), WithCredentialsProvider(p), HTTPClient(m.fakeS3.srv.Client()))
	for i := 0; i < 2; i++ {
		if err := s.Put(context.Background(), "k", strings.NewReader("v")); err != nil {
			t.Fatal(err)
		}
	}
	if m.puts[0].Get("X-Amz-Security-Token") != "t1" || m.puts[1].Get("X-Amz-Security-Token") != "t2" {
		t.Fatalf("tokens: %q %q", m.puts[0].Get("X-Amz-Security-Token"), m.puts[1].Get("X-Amz-Security-Token"))
	}
	bad := CredentialsProviderFunc(func(context.Context) (AWSCredentials, error) { return AWSCredentials{}, ErrNoCredentials })
	s = New(Bucket("bkt"), Endpoint(m.fakeS3.srv.URL), WithCredentialsProvider(bad), HTTPClient(m.fakeS3.srv.Client()))
	if err := s.Put(context.Background(), "k", strings.NewReader("v")); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v", err)
	}
}

func clearAWSEnv(t *testing.T) {
	t.Helper()

	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", "AWS_EC2_METADATA_DISABLED"} {
		t.Setenv(k, "")
	}
}

func TestEnvCredentials(t *testing.T) {
	clearAWSEnv(t)
	if _, err := EnvCredentials().Retrieve(context.Background()); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "AK")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SK")
	t.Setenv("AWS_SESSION_TOKEN", "ST")
	c, err := EnvCredentials().Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "AK" || c.SecretAccessKey != "SK" || c.SessionToken != "ST" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestContainerCredentialsFullURI(t *testing.T) {
	clearAWSEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ecs-token" {
			w.WriteHeader(403)
			return
		}
		fmt.Fprintf(w, `{"AccessKeyId":"AK","SecretAccessKey":"SK","Token":"TK","Expiration":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	defer srv.Close()
	if _, err := ContainerCredentials(nil).Retrieve(context.Background()); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("unset env: %v", err)
	}
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", srv.URL+"/creds")
	if _, err := ContainerCredentials(nil).Retrieve(context.Background()); err == nil {
		t.Fatal("missing auth token should fail")
	}
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN", "Bearer ecs-token")
	c, err := ContainerCredentials(nil).Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "AK" || c.SessionToken != "TK" || c.Expires.IsZero() {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestIMDSv2Credentials(t *testing.T) {
	clearAWSEnv(t)
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/latest/api/token":
			if r.Method != http.MethodPut || r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds") == "" {
				w.WriteHeader(400)
				return
			}
			fmt.Fprint(w, "imds-token")
			return
		}
		if r.Header.Get("X-aws-ec2-metadata-token") != "imds-token" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/latest/meta-data/iam/security-credentials/":
			fmt.Fprint(w, "my-role\n")
		case "/latest/meta-data/iam/security-credentials/my-role":
			fmt.Fprint(w, `{"Code":"Success","AccessKeyId":"AK","SecretAccessKey":"SK","Token":"TK","Expiration":"2099-01-01T00:00:00Z"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c, err := IMDSCredentials(srv.URL, nil).Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "AK" || c.SessionToken != "TK" {
		t.Fatalf("%+v %v (%v)", c, err, paths)
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	if _, err := IMDSCredentials(srv.URL, nil).Retrieve(context.Background()); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("disabled: %v", err)
	}
}

func TestChainSkipsMissingAndReportsRealErrors(t *testing.T) {
	none := CredentialsProviderFunc(func(context.Context) (AWSCredentials, error) { return AWSCredentials{}, ErrNoCredentials })
	boom := errors.New("boom")
	fail := CredentialsProviderFunc(func(context.Context) (AWSCredentials, error) { return AWSCredentials{}, boom })
	ok := StaticCredentials("A", "B", "")
	if c, err := ChainCredentials(none, ok).Retrieve(context.Background()); err != nil || c.AccessKeyID != "A" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := ChainCredentials(none, fail).Retrieve(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if _, err := ChainCredentials(none).Retrieve(context.Background()); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v", err)
	}
}

func TestCachedCredentialsRefreshBeforeExpiry(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	calls := 0
	src := CredentialsProviderFunc(func(context.Context) (AWSCredentials, error) {
		calls++
		return AWSCredentials{AccessKeyID: "A" + strconv.Itoa(calls), SecretAccessKey: "s", Expires: now.Add(time.Hour)}, nil
	})
	c := &cachedProvider{src: src, now: func() time.Time { return now }, skew: 5 * time.Minute}
	for i := 0; i < 3; i++ {
		if got, _ := c.Retrieve(context.Background()); got.AccessKeyID != "A1" {
			t.Fatalf("got %s", got.AccessKeyID)
		}
	}
	now = now.Add(56 * time.Minute)
	if got, _ := c.Retrieve(context.Background()); got.AccessKeyID != "A2" || calls != 2 {
		t.Fatalf("got %s after %d calls", got.AccessKeyID, calls)
	}
}

func TestPresignPut(t *testing.T) {
	m := newMPServer(t)
	s := m.store(SessionToken("tok"))
	up, err := s.PresignPut(context.Background(), "up/a.png", storage.UploadSignOptions{
		Expires: time.Minute, ContentType: "image/png", SSEKMSKeyID: "key-1", MinSize: 3, MaxSize: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if up.Method != "PUT" || up.Headers["Content-Type"] != "image/png" || up.Headers["x-amz-server-side-encryption"] != "aws:kms" {
		t.Fatalf("%+v", up)
	}
	put := func(ct string, body string) int {
		req, _ := http.NewRequest("PUT", up.URL, strings.NewReader(body))
		for k, v := range up.Headers {
			req.Header.Set(k, v)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		m.fakeS3.quiet = true
		resp, err := m.fakeS3.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := put("", "abc"); got != 200 {
		t.Fatalf("valid upload status %d", got)
	}
	if string(m.fakeS3.objects["up/a.png"].data) != "abc" {
		t.Fatal("object not stored")
	}
	if got := put("text/html", "abc"); got != 403 {
		t.Fatalf("wrong content type status %d", got)
	}
	if got := put("", "abcd"); got != 403 {
		t.Fatalf("wrong size status %d", got)
	}
	if _, err := s.PresignPut(context.Background(), "k", storage.UploadSignOptions{MaxSize: 10}); err == nil {
		t.Fatal("range on PUT should be refused")
	}
	if _, err := s.PresignPut(context.Background(), "../k", storage.UploadSignOptions{}); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("err = %v", err)
	}
}

func TestPresignPost(t *testing.T) {
	s := New(Bucket("bkt"), Endpoint("https://s3.example.test"), Credentials(testAccess, testSecret), SessionToken("tok"), Prefix("p"))
	s.now = func() time.Time { return time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC) }
	post, err := s.PresignPost(context.Background(), "u/a.pdf", storage.UploadSignOptions{
		Expires: 10 * time.Minute, ContentType: "application/pdf", MinSize: 1, MaxSize: 1 << 20, SSEKMSKeyID: "k-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if post.URL != "https://s3.example.test/bkt" {
		t.Fatalf("url %s", post.URL)
	}
	f := post.Fields
	if f["key"] != "p/u/a.pdf" || f["x-amz-security-token"] != "tok" || f["Content-Type"] != "application/pdf" || f["x-amz-server-side-encryption"] != "aws:kms" {
		t.Fatalf("fields %v", f)
	}
	raw, err := base64.StdEncoding.DecodeString(f["policy"])
	if err != nil {
		t.Fatal(err)
	}
	var pol struct {
		Expiration string
		Conditions []json.RawMessage
	}
	if err := json.Unmarshal(raw, &pol); err != nil {
		t.Fatal(err)
	}
	if pol.Expiration != "2026-12-02T10:10:00.000Z" {
		t.Fatalf("expiration %s", pol.Expiration)
	}
	var conds []string
	for _, c := range pol.Conditions {
		conds = append(conds, string(c))
	}
	sort.Strings(conds)
	joined := strings.Join(conds, "\n")
	for _, want := range []string{
		`["content-length-range",1,1048576]`,
		`["eq","$Content-Type","application/pdf"]`,
		`["eq","$key","p/u/a.pdf"]`,
		`{"bucket":"bkt"}`,
		`{"x-amz-server-side-encryption":"aws:kms"}`,
		`{"x-amz-server-side-encryption-aws-kms-key-id":"k-1"}`,
		`{"x-amz-security-token":"tok"}`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("policy missing %s in:\n%s", want, joined)
		}
	}
	k := hm([]byte("AWS4"+testSecret), "20261202")
	k = hm(hm(hm(k, "us-east-1"), "s3"), "aws4_request")
	if want := hex.EncodeToString(hm(k, f["policy"])); f["x-amz-signature"] != want {
		t.Fatalf("signature %s want %s", f["x-amz-signature"], want)
	}
	if !post.Expires.Equal(time.Date(2026, 12, 2, 10, 10, 0, 0, time.UTC)) {
		t.Fatalf("expires %v", post.Expires)
	}

	plain, err := New(Bucket("bkt"), Endpoint("https://s3.example.test"), Credentials(testAccess, testSecret)).PresignPost(context.Background(), "k", storage.UploadSignOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain.Fields["policy"], "content-length") {
		t.Fatal("no size options, but the policy has a size condition")
	}
	if _, ok := plain.Fields["x-amz-security-token"]; ok {
		t.Fatal("unexpected token field")
	}
}

func TestStoreImplementsUploadSigner(t *testing.T) {
	var _ storage.UploadSigner = New()
}
