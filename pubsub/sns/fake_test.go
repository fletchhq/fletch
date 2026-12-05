package sns_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssns "github.com/aws/aws-sdk-go-v2/service/sns"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
)

const (
	region  = "us-east-1"
	account = "123456789012"
	certURL = "https://sns.us-east-1.amazonaws.com/SimpleNotificationService-0000000000000000000000.pem"
)

// arnOf and topicOfARN map any topic to an SNS-safe ARN and back.
func arnOf(topic string) (string, error) {
	return "arn:aws:sns:" + region + ":" + account + ":t-" + hex.EncodeToString([]byte(topic)), nil
}

func topicOfARN(arn string) (string, bool) {
	_, name, ok := strings.Cut(arn, ":"+account+":t-")
	if !ok {
		return "", false
	}
	raw, err := hex.DecodeString(name)
	return string(raw), err == nil
}

var (
	keyOnce sync.Once
	sigKey  *rsa.PrivateKey
	sigPEM  []byte
	caPool  *x509.CertPool
	caCert  *x509.Certificate
	caKey   *rsa.PrivateKey
)

// newCert issues a certificate for key from parent (signed by parentKey),
// or a self-signed one when parent is nil.
func newCert(cn string, ca bool, key *rsa.PrivateKey, parent *x509.Certificate, parentKey *rsa.PrivateKey, aia ...string) *x509.Certificate {
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IssuingCertificateURL: aia,
	}
	if ca {
		tmpl.IsCA, tmpl.BasicConstraintsValid, tmpl.KeyUsage = true, true, x509.KeyUsageCertSign
	} else {
		tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	}
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		panic(err)
	}
	c, _ := x509.ParseCertificate(der)
	return c
}

func pemOf(certs ...*x509.Certificate) []byte {
	var out []byte
	for _, c := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	return out
}

func mustKey() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}

// signingCert returns a certificate standing in for AWS's, issued by a
// test root CA that rootPool trusts.
func signingCert(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()

	keyOnce.Do(func() {
		caKey = mustKey()
		caCert = newCert("Test Root CA", true, caKey, nil, nil)
		caPool = x509.NewCertPool()
		caPool.AddCert(caCert)
		sigKey = mustKey()
		sigPEM = pemOf(newCert("sns.amazonaws.com", false, sigKey, caCert, caKey))
	})
	return sigKey, sigPEM
}

func rootPool(t *testing.T) *x509.CertPool {
	t.Helper()

	signingCert(t)
	return caPool
}

// notification is an SNS HTTP/SQS message as JSON.
type notification map[string]any

// sign signs n as SNS does: "Key\nValue\n" over the type's fields in
// order, RSA PKCS#1 v1.5 with SHA1 (version 1) or SHA256 (version 2).
func sign(t *testing.T, n notification, version string) {
	t.Helper()

	key, _ := signingCert(t)
	signWith(t, key, n, version)
}

func signWith(t *testing.T, key *rsa.PrivateKey, n notification, version string) {
	t.Helper()

	fields := []string{"Message", "MessageId", "Subject", "Timestamp", "TopicArn", "Type"}
	if n["Type"] != "Notification" {
		fields = []string{"Message", "MessageId", "SubscribeURL", "Timestamp", "Token", "TopicArn", "Type"}
	}
	var buf bytes.Buffer
	for _, f := range fields {
		v, ok := n[f]
		if !ok {
			continue
		}
		fmt.Fprintf(&buf, "%s\n%s\n", f, v)
	}
	h, sum := crypto.SHA256, sha256.Sum256(buf.Bytes())
	digest := sum[:]
	if version == "1" {
		s1 := sha1.Sum(buf.Bytes())
		h, digest = crypto.SHA1, s1[:]
	}
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, h, digest)
	if err != nil {
		t.Fatal(err)
	}
	n["SignatureVersion"] = version
	n["Signature"] = base64.StdEncoding.EncodeToString(sig)
	if _, ok := n["SigningCertURL"]; !ok {
		n["SigningCertURL"] = certURL
	}
}

// awsHosts answers the requests the webhook makes to AWS: the signing
// certificate and ConfirmSubscription. It records every request.
type awsHosts struct {
	mu       sync.Mutex
	requests []string
}

func (a *awsHosts) client(t *testing.T) *http.Client {
	t.Helper()

	_, certPEM := signingCert(t)
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		a.mu.Lock()
		a.requests = append(a.requests, r.URL.String())
		a.mu.Unlock()
		resp := func(code int, body []byte) (*http.Response, error) {
			return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}, Request: r}, nil
		}
		if r.URL.Scheme != "https" || r.URL.Host != "sns."+region+".amazonaws.com" {
			return nil, errors.New("test transport: no route to " + r.URL.Host)
		}
		switch {
		case r.URL.Path == strings.TrimPrefix(certURL, "https://sns.us-east-1.amazonaws.com"):
			return resp(200, certPEM)
		case r.URL.Query().Get("Action") == "ConfirmSubscription":
			return resp(200, []byte("<ConfirmSubscriptionResponse/>"))
		}
		return resp(404, nil)
	})}
}

func (a *awsHosts) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.requests...)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeSNS speaks the query protocol the SDK uses for Publish, then fans
// each message out like SNS: as a JSON notification to subscribed SQS
// queues, and as a signed POST to subscribed HTTPS endpoints.
type fakeSNS struct {
	t   *testing.T
	srv *httptest.Server
	sqs *fakeSQS

	mu        sync.Mutex
	seq       int
	queueSubs map[string][]string
	hooks     []string
	published []url.Values
	failNext  bool
}

func newFakeSNS(t *testing.T, sqs *fakeSQS) *fakeSNS {
	t.Helper()

	f := &fakeSNS{t: t, sqs: sqs, queueSubs: map[string][]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSNS) client() *awssns.Client {
	return awssns.New(awssns.Options{
		Region: region, BaseEndpoint: aws.String(f.srv.URL), Credentials: aws.AnonymousCredentials{}, RetryMaxAttempts: 1,
	})
}

// queueFor creates the queue of topic's group and subscribes it.
func (f *fakeSNS) queueFor(topic, group string) string {
	arn, _ := arnOf(topic)
	u := f.sqs.ensure(hex.EncodeToString([]byte(topic)) + "-" + group)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.queueSubs[arn] {
		if x == u {
			return u
		}
	}
	f.queueSubs[arn] = append(f.queueSubs[arn], u)
	return u
}

func (f *fakeSNS) addHook(u string) {
	f.mu.Lock()
	f.hooks = append(f.hooks, u)
	f.mu.Unlock()
}

func (f *fakeSNS) publishes() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.published...)
}

func (f *fakeSNS) serve(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || r.Form.Get("Action") != "Publish" {
		http.Error(w, "unsupported", 400)
		return
	}
	f.mu.Lock()
	f.published = append(f.published, r.Form)
	f.seq++
	id := fmt.Sprintf("sns-%d", f.seq)
	fail := f.failNext
	f.failNext = false
	arn := r.Form.Get("TopicArn")
	queues := append([]string(nil), f.queueSubs[arn]...)
	hooks := append([]string(nil), f.hooks...)
	f.mu.Unlock()
	if fail {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(500)
		fmt.Fprint(w, `<ErrorResponse><Error><Type>Receiver</Type><Code>InternalError</Code><Message>try again</Message></Error></ErrorResponse>`)
		return
	}
	attrs := map[string]any{}
	for i := 1; ; i++ {
		p := "MessageAttributes.entry." + strconv.Itoa(i)
		name := r.Form.Get(p + ".Name")
		if name == "" {
			break
		}
		attrs[name] = map[string]string{"Type": r.Form.Get(p + ".Value.DataType"), "Value": r.Form.Get(p + ".Value.StringValue")}
	}
	n := notification{
		"Type": "Notification", "MessageId": id, "TopicArn": arn, "Message": r.Form.Get("Message"),
		"Timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "MessageAttributes": attrs,
		"UnsubscribeURL": "https://sns.us-east-1.amazonaws.com/?Action=Unsubscribe",
	}
	if subject := r.Form.Get("Subject"); subject != "" {
		n["Subject"] = subject
	}
	sign(f.t, n, "1")
	body, _ := json.Marshal(n)
	for _, q := range queues {
		if _, err := f.sqs.send(q, string(body), 0, "", ""); err != nil {
			f.t.Errorf("fake sns: deliver to %s: %v", q, err)
		}
	}
	for _, h := range hooks {
		res, err := http.Post(h, "text/plain; charset=UTF-8", bytes.NewReader(body))
		if err != nil {
			continue
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			f.t.Errorf("fake sns: webhook answered %s", res.Status)
		}
	}
	w.Header().Set("Content-Type", "text/xml")
	fmt.Fprintf(w, `<PublishResponse xmlns="http://sns.amazonaws.com/doc/2010-03-31/"><PublishResult><MessageId>%s</MessageId></PublishResult><ResponseMetadata><RequestId>req-%s</RequestId></ResponseMetadata></PublishResponse>`, id, id)
}

// fakeSQS is an in-memory SQS speaking the AWS JSON 1.0 protocol, after
// quiver/sqs's fake: visibility, receive counts, receipt handles that
// change on every receive, and the MD5 checksums the SDK verifies.
type fakeSQS struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	queues   map[string]*fakeQueue
	receipts map[string]bool
	seq      int
}

type fakeQueue struct{ msgs []*fakeMsg }

type fakeMsg struct {
	id, body  string
	visibleAt time.Time
	receipt   string
	received  int
}

func newFakeSQS(t *testing.T) *fakeSQS {
	t.Helper()

	f := &fakeSQS{t: t, queues: map[string]*fakeQueue{}, receipts: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSQS) ensure(name string) string {
	u := f.srv.URL + "/" + account + "/" + name
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.queues[u] == nil {
		f.queues[u] = &fakeQueue{}
	}
	return u
}

func (f *fakeSQS) client() *awssqs.Client {
	return awssqs.New(awssqs.Options{
		Region: region, BaseEndpoint: aws.String(f.srv.URL), Credentials: aws.AnonymousCredentials{}, RetryMaxAttempts: 1,
	})
}

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

type apiError struct{ code, msg string }

func (e apiError) Error() string { return e.code + ": " + e.msg }

func (f *fakeSQS) serve(w http.ResponseWriter, r *http.Request) {
	op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AmazonSQS.")
	var in map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(in[k], &s)
		return s
	}
	num := func(k string) int {
		var n int
		_ = json.Unmarshal(in[k], &n)
		return n
	}
	var out any
	var err error
	switch op {
	case "ReceiveMessage":
		out, err = f.receive(r.Context(), str("QueueUrl"), num("VisibilityTimeout"), num("WaitTimeSeconds"))
	case "DeleteMessage":
		err = f.delete(str("QueueUrl"), str("ReceiptHandle"))
		out = map[string]any{}
	case "ChangeMessageVisibility":
		err = f.changeVisibility(str("QueueUrl"), str("ReceiptHandle"), num("VisibilityTimeout"))
		out = map[string]any{}
	default:
		err = apiError{"UnsupportedOperation", op}
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.0")
	if err != nil {
		e, ok := err.(apiError)
		if !ok {
			e = apiError{"InternalError", err.Error()}
		}
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"__type": e.code, "message": e.msg})
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeSQS) queue(u string) (*fakeQueue, error) {
	q, ok := f.queues[u]
	if !ok {
		return nil, apiError{"QueueDoesNotExist", u}
	}
	return q, nil
}

func (f *fakeSQS) send(u, body string, _ int, _, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, err := f.queue(u)
	if err != nil {
		return "", err
	}
	f.seq++
	id := fmt.Sprintf("msg-%d", f.seq)
	q.msgs = append(q.msgs, &fakeMsg{id: id, body: body, visibleAt: time.Now()})
	return id, nil
}

func (f *fakeSQS) receive(ctx context.Context, u string, visibility, wait int) (any, error) {
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	for {
		msg, err := f.receiveOne(u, visibility)
		if err != nil || msg != nil || time.Now().After(deadline) || ctx.Err() != nil {
			msgs := []any{}
			if msg != nil {
				msgs = append(msgs, msg)
			}
			return map[string]any{"Messages": msgs}, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *fakeSQS) receiveOne(u string, visibility int) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, err := f.queue(u)
	if err != nil {
		return nil, err
	}
	if visibility == 0 {
		visibility = 30
	}
	now := time.Now()
	for _, m := range q.msgs {
		if m.visibleAt.After(now) {
			continue
		}
		f.seq++
		m.received++
		m.receipt = fmt.Sprintf("rh-%s-%d", m.id, f.seq)
		f.receipts[m.receipt] = true
		m.visibleAt = now.Add(time.Duration(visibility) * time.Second)
		return map[string]any{
			"MessageId": m.id, "ReceiptHandle": m.receipt, "Body": m.body, "MD5OfBody": md5hex(m.body),
			"Attributes": map[string]string{"ApproximateReceiveCount": strconv.Itoa(m.received)},
		}, nil
	}
	return nil, nil
}

func (f *fakeSQS) find(q *fakeQueue, receipt string) (int, error) {
	for i, m := range q.msgs {
		if m.receipt == receipt {
			return i, nil
		}
	}
	if f.receipts[receipt] {
		return -1, nil
	}
	return -1, apiError{"ReceiptHandleIsInvalid", receipt}
}

func (f *fakeSQS) delete(u, receipt string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, err := f.queue(u)
	if err != nil {
		return err
	}
	i, err := f.find(q, receipt)
	if err != nil || i < 0 {
		return err
	}
	q.msgs = append(q.msgs[:i], q.msgs[i+1:]...)
	return nil
}

func (f *fakeSQS) changeVisibility(u, receipt string, visibility int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, err := f.queue(u)
	if err != nil {
		return err
	}
	if visibility < 0 || visibility > 43200 {
		return apiError{"InvalidParameterValue", "VisibilityTimeout must be 0-43200"}
	}
	i, err := f.find(q, receipt)
	if err != nil {
		return err
	}
	if i < 0 {
		return apiError{"MessageNotInflight", receipt}
	}
	q.msgs[i].visibleAt = time.Now().Add(time.Duration(visibility) * time.Second)
	return nil
}
