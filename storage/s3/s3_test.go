package s3

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/storagetest"
)

const (
	testAccess = "AKIDEXAMPLE"
	testSecret = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"
)

type object struct {
	data []byte
	mod  time.Time
	hdr  http.Header
}

type fakeS3 struct {
	t       *testing.T
	quiet   bool
	bucket  string
	vhost   bool
	mu      sync.Mutex
	objects map[string]object
	srv     *httptest.Server
	region  string
	base    string
	paths   []string

	deleteBatches []int
	deleteFail    map[string]bool
	copyBodyError bool
	ignoreRange   bool
	headers       []http.Header
}

func newFake(t *testing.T, bucket string, vhost bool, region string) *fakeS3 {
	t.Helper()

	f := &fakeS3{t: t, bucket: bucket, vhost: vhost, objects: map[string]object{}, region: region}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func hm(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func encodeQ(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func (f *fakeS3) verify(r *http.Request) error {
	q := r.URL.Query()
	var credential, signedHeaders, sig, amzDate, payload string
	if auth := r.Header.Get("Authorization"); auth != "" {
		rest, ok := strings.CutPrefix(auth, "AWS4-HMAC-SHA256 ")
		if !ok {
			return fmt.Errorf("bad auth scheme %q", auth)
		}
		for _, part := range strings.Split(rest, ", ") {
			k, v, _ := strings.Cut(part, "=")
			switch k {
			case "Credential":
				credential = v
			case "SignedHeaders":
				signedHeaders = v
			case "Signature":
				sig = v
			}
		}
		amzDate = r.Header.Get("X-Amz-Date")
		payload = r.Header.Get("X-Amz-Content-Sha256")
	} else if q.Get("X-Amz-Signature") != "" {
		credential, signedHeaders, sig, amzDate = q.Get("X-Amz-Credential"), q.Get("X-Amz-SignedHeaders"), q.Get("X-Amz-Signature"), q.Get("X-Amz-Date")
		payload = "UNSIGNED-PAYLOAD"
		q.Del("X-Amz-Signature")
	} else {
		return fmt.Errorf("unsigned request")
	}
	cp := strings.Split(credential, "/")
	if len(cp) != 5 || cp[0] != testAccess || cp[2] != f.region || cp[3] != "s3" || cp[4] != "aws4_request" {
		return fmt.Errorf("bad credential %q", credential)
	}
	if _, err := time.Parse("20060102T150405Z", amzDate); err != nil || !strings.HasPrefix(amzDate, cp[1]) {
		return fmt.Errorf("bad date %q", amzDate)
	}
	if r.Header.Get("Authorization") != "" && r.Method == http.MethodPut {
		body, _ := io.ReadAll(r.Body)
		h := sha256.Sum256(body)
		if hex.EncodeToString(h[:]) != payload {
			return fmt.Errorf("payload hash mismatch")
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
	}
	var keys []string
	for k, vs := range q {
		for _, v := range vs {
			keys = append(keys, encodeQ(k)+"="+encodeQ(v))
		}
	}
	sort.Strings(keys)
	var hdr strings.Builder
	for _, name := range strings.Split(signedHeaders, ";") {
		v := r.Header.Get(name)
		if name == "host" {
			v = r.Host
		}
		hdr.WriteString(name + ":" + strings.TrimSpace(v) + "\n")
	}
	path, _, _ := strings.Cut(r.RequestURI, "?")
	canonical := strings.Join([]string{r.Method, path, strings.Join(keys, "&"), hdr.String(), signedHeaders, payload}, "\n")
	ch := sha256.Sum256([]byte(canonical))
	sts := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + strings.Join(cp[1:], "/") + "\n" + hex.EncodeToString(ch[:])
	k := hm([]byte("AWS4"+testSecret), cp[1])
	k = hm(k, cp[2])
	k = hm(k, "s3")
	k = hm(k, "aws4_request")
	if want := hex.EncodeToString(hm(k, sts)); want != sig {
		return fmt.Errorf("signature mismatch")
	}
	return nil
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := f.verify(r); err != nil {
		if !f.quiet {
			f.t.Errorf("verify %s %s: %v", r.Method, r.RequestURI, err)
		}
		writeErr(w, 403, "SignatureDoesNotMatch", err.Error())
		return
	}
	path := r.URL.Path
	if f.base != "" {
		rest, ok := strings.CutPrefix(path, f.base)
		if !ok {
			writeErr(w, 404, "NoSuchBucket", "missing base path")
			return
		}
		path = rest
		f.mu.Lock()
		f.paths = append(f.paths, r.Method+" "+r.URL.EscapedPath())
		f.mu.Unlock()
	}
	if f.vhost {
		host, _, _ := net.SplitHostPort(r.Host)
		if host != f.bucket+".s3.test" {
			f.t.Errorf("host %q is not virtual-host style", r.Host)
			writeErr(w, 400, "InvalidRequest", "host")
			return
		}
		path = "/" + f.bucket + path
	}
	rest, ok := strings.CutPrefix(path, "/"+f.bucket)
	if !ok {
		writeErr(w, 404, "NoSuchBucket", "no bucket")
		return
	}
	key := strings.TrimPrefix(rest, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headers = append(f.headers, r.Header.Clone())
	_, isDelete := r.URL.Query()["delete"]
	switch {
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2":
		f.list(w, r)
	case r.Method == http.MethodPost && key == "" && isDelete:
		f.deleteMany(w, r)
	case r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "":
		src, err := url.PathUnescape(r.Header.Get("X-Amz-Copy-Source"))
		if err != nil || !strings.HasPrefix(src, f.bucket+"/") {
			writeErr(w, 400, "InvalidArgument", "copy source")
			return
		}
		o, ok := f.objects[strings.TrimPrefix(src, f.bucket+"/")]
		if !ok {
			writeErr(w, 404, "NoSuchKey", "missing")
			return
		}
		if f.copyBodyError {
			fmt.Fprint(w, "<Error><Code>InternalError</Code><Message>copy failed late</Message></Error>")
			return
		}
		hdr := o.hdr.Clone()
		if acl := r.Header.Get("X-Amz-Acl"); acl != "" {
			hdr.Set("X-Amz-Acl", acl)
		}
		f.objects[key] = object{data: o.data, mod: time.Now(), hdr: hdr}
		fmt.Fprint(w, "<CopyObjectResult><ETag>\"x\"</ETag></CopyObjectResult>")
	case r.Method == http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		hdr := http.Header{}
		for k, v := range r.Header {
			if k == "Content-Type" || k == "Cache-Control" || k == "Content-Disposition" || k == "X-Amz-Acl" || strings.HasPrefix(k, "X-Amz-Meta-") {
				hdr[k] = v
			}
		}
		f.objects[key] = object{data: b, mod: time.Now(), hdr: hdr}
		w.Header().Set("ETag", etagOf(b))
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		o, ok := f.objects[key]
		if !ok {
			if r.Method == http.MethodGet {
				writeErr(w, 404, "NoSuchKey", "missing")
			} else {
				w.WriteHeader(404)
			}
			return
		}
		for k, v := range o.hdr {
			if k != "X-Amz-Acl" {
				w.Header()[k] = v
			}
		}
		w.Header().Set("ETag", etagOf(o.data))
		w.Header().Set("Last-Modified", o.mod.UTC().Format(http.TimeFormat))
		data := o.data
		if rng := r.Header.Get("Range"); rng != "" && !f.ignoreRange {
			start, end, ok := parseRange(rng, int64(len(data)))
			if !ok {
				writeErr(w, 416, "InvalidRange", "range")
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
			w.WriteHeader(206)
			_, _ = w.Write(data[start : end+1])
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(204)
	default:
		w.WriteHeader(405)
	}
}

func etagOf(b []byte) string {
	h := sha256.Sum256(b)
	return `"` + hex.EncodeToString(h[:16]) + `"`
}

func parseRange(v string, size int64) (start, end int64, ok bool) {
	spec, found := strings.CutPrefix(v, "bytes=")
	a, b, found2 := strings.Cut(spec, "-")
	if !found || !found2 {
		return 0, 0, false
	}
	if _, err := fmt.Sscan(a, &start); err != nil || start >= size {
		return 0, 0, false
	}
	end = size - 1
	if b != "" {
		if _, err := fmt.Sscan(b, &end); err != nil || end < start {
			return 0, 0, false
		}
		end = min(end, size-1)
	}
	return start, end, true
}

func (f *fakeS3) deleteMany(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	sum := md5.Sum(body)
	if r.Header.Get("Content-Md5") != base64.StdEncoding.EncodeToString(sum[:]) {
		writeErr(w, 400, "BadDigest", "content-md5")
		return
	}
	var req struct {
		Quiet   bool `xml:"Quiet"`
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	if err := xml.Unmarshal(body, &req); err != nil || len(req.Objects) > 1000 {
		writeErr(w, 400, "MalformedXML", "delete")
		return
	}
	f.deleteBatches = append(f.deleteBatches, len(req.Objects))
	var out strings.Builder
	out.WriteString("<DeleteResult>")
	for _, o := range req.Objects {
		if f.deleteFail[o.Key] {
			fmt.Fprintf(&out, "<Error><Key>%s</Key><Code>AccessDenied</Code><Message>denied</Message></Error>", o.Key)
			continue
		}
		delete(f.objects, o.Key)
	}
	out.WriteString("</DeleteResult>")
	fmt.Fprint(w, out.String())
}

func (f *fakeS3) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	after := q.Get("continuation-token")
	page := 2
	if mk := q.Get("max-keys"); mk != "" {
		_, _ = fmt.Sscan(mk, &page)
		page = min(page, 2)
	}
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	type content struct {
		Key          string
		Size         int
		LastModified string
	}
	type common struct{ Prefix string }
	enc := func(k string) string { return k }
	if r.URL.Query().Get("encoding-type") == "url" {
		enc = url.QueryEscape
	}
	res := struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		IsTruncated           bool
		NextContinuationToken string `xml:",omitempty"`
		Contents              []content
		CommonPrefixes        []common
	}{}
	last, n := "", 0
	for _, k := range keys {
		entry, isPrefix := k, false
		if delim != "" {
			if i := strings.Index(k[len(prefix):], delim); i >= 0 {
				entry, isPrefix = k[:len(prefix)+i+len(delim)], true
			}
		}
		if (after != "" && entry <= after) || (isPrefix && entry == last) {
			continue
		}
		if n == page {
			res.IsTruncated = true
			res.NextContinuationToken = last
			break
		}
		if isPrefix {
			res.CommonPrefixes = append(res.CommonPrefixes, common{enc(entry)})
		} else {
			o := f.objects[k]
			res.Contents = append(res.Contents, content{enc(k), len(o.data), o.mod.UTC().Format(time.RFC3339)})
		}
		last = entry
		n++
	}
	_ = xml.NewEncoder(w).Encode(res)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, msg)
}

func (f *fakeS3) client() *http.Client {
	addr := f.srv.Listener.Addr().String()
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
}

func TestPathStyleConformance(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) storage.Store {
		t.Helper()

		f := newFake(t, "bkt", false, "us-east-1")
		return New(Bucket("bkt"), Endpoint(f.srv.URL), Credentials(testAccess, testSecret), HTTPClient(f.srv.Client()))
	})
}

func TestVirtualHostConformance(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) storage.Store {
		t.Helper()

		f := newFake(t, "bkt", true, "us-east-1")
		return New(Bucket("bkt"), Endpoint("http://s3.test:80"), PathStyle(false), Credentials(testAccess, testSecret), HTTPClient(f.client()))
	})
}

func TestR2Config(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) storage.Store {
		t.Helper()

		f := newFake(t, "bkt", false, "auto")
		s := New(Bucket("bkt"), Endpoint(f.srv.URL), Region("auto"), Credentials(testAccess, testSecret), Prefix("/app/"), HTTPClient(f.srv.Client()))
		return s
	})
	s := New(Endpoint("https://acct.r2.cloudflarestorage.com"))
	if s.region != "auto" {
		t.Fatalf("R2 region = %q", s.region)
	}
	if New().region != "us-east-1" {
		t.Fatal("default region")
	}
}

func TestPrefixListAndSignedURL(t *testing.T) {
	f := newFake(t, "bkt", false, "us-east-1")
	s := New(Bucket("bkt"), Endpoint(f.srv.URL), Prefix("p"), Credentials(testAccess, testSecret), HTTPClient(f.srv.Client()))
	ctx := context.Background()
	for _, k := range []string{"a/one file.txt", "a/two", "a/three", "b/four"} {
		if err := s.Put(ctx, k, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := f.objects["p/a/one file.txt"]; !ok {
		t.Fatalf("prefix or key escaping not applied: %v", f.objects)
	}
	got, err := s.ListAll(ctx, "a/")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range got {
		keys = append(keys, o.Key)
	}
	if want := "a/one file.txt,a/three,a/two"; strings.Join(keys, ",") != want {
		t.Fatalf("List = %v, want %s (pagination across 2-item pages)", keys, want)
	}
	u, err := s.SignedURL(ctx, "a/one file.txt", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(b) != "x" {
		t.Fatalf("presigned GET = %d %q", resp.StatusCode, b)
	}
	if _, err := s.SignedURL(ctx, "k", 8*24*time.Hour); err == nil {
		t.Fatal("ttl over 7 days accepted")
	}
}

func TestBadCredentialsAndErrors(t *testing.T) {
	f := newFake(t, "bkt", false, "us-east-1")
	f.quiet = true
	s := New(Bucket("bkt"), Endpoint(f.srv.URL), Credentials(testAccess, "wrong"), HTTPClient(f.srv.Client()))
	err := s.Put(context.Background(), "k", strings.NewReader("x"))
	if err == nil || !strings.Contains(err.Error(), "SignatureDoesNotMatch") {
		t.Fatalf("err = %v", err)
	}
	if err := New(Endpoint(f.srv.URL)).Put(context.Background(), "k", strings.NewReader("x")); err != errNoBucket {
		t.Fatalf("missing bucket err = %v", err)
	}
}

func TestDescribeRedactsCredentials(t *testing.T) {
	d := New(Bucket("b"), Endpoint("https://e.example"), Credentials(testAccess, testSecret)).Describe()
	for k, v := range d.Settings {
		if strings.Contains(v, testAccess) || strings.Contains(v, testSecret) {
			t.Errorf("%s leaks %q", k, v)
		}
	}
	if d.Settings["secret_key"] != storage.Redacted || d.Settings["access_key"] != storage.Redacted {
		t.Fatalf("settings = %v", d.Settings)
	}
}

func TestDescribeRedactsEndpointURL(t *testing.T) {
	d := New(Bucket("b"), Endpoint("https://user:qa-password@example.invalid/api?token=qa-token")).Describe()
	got := d.Settings["endpoint"]
	if strings.Contains(got, "qa-password") || strings.Contains(got, "qa-token") {
		t.Fatalf("endpoint leaked: %q", got)
	}
	if got != "https://example.invalid/api" {
		t.Fatalf("endpoint = %q", got)
	}
}

func TestEndpointBasePath(t *testing.T) {
	var f *fakeS3
	storagetest.Run(t, func(t *testing.T) storage.Store {
		t.Helper()

		f = newFake(t, "bkt", false, "us-east-1")
		f.base = "/gateway"
		return New(Bucket("bkt"), Endpoint(f.srv.URL+"/gateway/"), Credentials(testAccess, testSecret), HTTPClient(f.srv.Client()))
	})
	f = newFake(t, "bkt", false, "us-east-1")
	f.base = "/gateway"
	s := New(Bucket("bkt"), Endpoint(f.srv.URL+"/gateway"), Credentials(testAccess, testSecret), HTTPClient(f.srv.Client()))
	ctx := context.Background()
	if err := s.Put(ctx, "a b.txt", strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}
	rc, err := s.Open(ctx, "a b.txt")
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	if _, err := s.Stat(ctx, "a b.txt"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ListAll(ctx, ""); err != nil || len(got) != 1 {
		t.Fatalf("List = %v, %v", got, err)
	}
	if err := s.Delete(ctx, "a b.txt"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"PUT /gateway/bkt/a%20b.txt", "GET /gateway/bkt/a%20b.txt", "HEAD /gateway/bkt/a%20b.txt",
		"GET /gateway/bkt", "DELETE /gateway/bkt/a%20b.txt",
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Join(f.paths, "|") != strings.Join(want, "|") {
		t.Fatalf("paths = %v\nwant %v", f.paths, want)
	}
}

func TestEndpointQueryOrFragmentRejected(t *testing.T) {
	for _, ep := range []string{"https://proxy.example/gateway?x=1", "https://proxy.example/gateway#frag", "https://proxy.example/gateway?"} {
		s := New(Bucket("bkt"), Endpoint(ep), Credentials(testAccess, testSecret))
		ctx := context.Background()
		if err := s.Put(ctx, "k", strings.NewReader("x")); err == nil || !strings.Contains(err.Error(), "query string or fragment") {
			t.Errorf("%s: Put err = %v", ep, err)
		}
		if _, err := s.ListAll(ctx, ""); err == nil || !strings.Contains(err.Error(), "query string or fragment") {
			t.Errorf("%s: List err = %v", ep, err)
		}
		if _, err := s.SignedURL(ctx, "k", time.Minute); err == nil {
			t.Errorf("%s: SignedURL accepted", ep)
		}
	}
}
