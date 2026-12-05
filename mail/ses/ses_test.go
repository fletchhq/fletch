package ses

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/mail/mailtest"
)

const (
	testAccess = "AKIDEXAMPLE"
	testSecret = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"
)

type fake struct {
	mu     sync.Mutex
	last   map[string]any
	hdr    http.Header
	status int
	srv    *httptest.Server
}

func newFake(t *testing.T) *fake {
	t.Helper()

	f := &fake{status: 200}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := verify(r, b); err != nil {
			t.Errorf("verify: %v", err)
			w.WriteHeader(403)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.status != 200 {
			w.Header().Set("X-Amzn-ErrorType", "BadRequestException:http://internal.amazon.com/coral/")
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(`{"message":"Email address is not verified."}`))
			return
		}
		f.hdr = r.Header.Clone()
		if r.URL.Path != "/v2/email/outbound-emails" || r.Method != "POST" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		f.last = map[string]any{}
		if err := json.Unmarshal(b, &f.last); err != nil {
			t.Errorf("bad JSON: %v", err)
		}
		_, _ = w.Write([]byte(`{"MessageId":"abc"}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func verify(r *http.Request, body []byte) error {
	auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), algorithm+" ")
	if !ok {
		return errors.New("no SigV4 authorization")
	}
	var cred, signed, sig string
	for _, p := range strings.Split(auth, ", ") {
		k, v, _ := strings.Cut(p, "=")
		switch k {
		case "Credential":
			cred = v
		case "SignedHeaders":
			signed = v
		case "Signature":
			sig = v
		}
	}
	cp := strings.Split(cred, "/")
	if len(cp) != 5 || cp[0] != testAccess || cp[3] != "ses" {
		return fmt.Errorf("bad credential %q", cred)
	}
	var hdr strings.Builder
	for _, n := range strings.Split(signed, ";") {
		v := r.Header.Get(n)
		if n == "host" {
			v = r.Host
		}
		hdr.WriteString(n + ":" + strings.TrimSpace(v) + "\n")
	}
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, hdr.String(), signed, sha256Hex(body)}, "\n")
	date := r.Header.Get("X-Amz-Date")
	sts := strings.Join([]string{algorithm, date, strings.Join(cp[1:], "/"), sha256Hex([]byte(canonical))}, "\n")
	k := hmacSHA256([]byte("AWS4"+testSecret), cp[1])
	k = hmacSHA256(k, cp[2])
	k = hmacSHA256(k, "ses")
	k = hmacSHA256(k, "aws4_request")
	if hex.EncodeToString(hmacSHA256(k, sts)) != sig {
		return errors.New("signature mismatch")
	}
	return nil
}

func (f *fake) mailer(opts ...Option) *Mailer {
	return New(append([]Option{Endpoint(f.srv.URL), Credentials(testAccess, testSecret), HTTPClient(f.srv.Client())}, opts...)...)
}

func TestConformance(t *testing.T) {
	mailtest.Run(t, func(t *testing.T) mail.Mailer {
		t.Helper()
		return newFake(t).mailer()
	})
}

func TestSimplePayload(t *testing.T) {
	f := newFake(t)
	err := f.mailer(ConfigurationSet("cs")).Send(context.Background(), mail.Message{
		From: "A <a@example.com>", To: []string{"b@example.com"}, CC: []string{"c@example.com"}, BCC: []string{"d@example.com"},
		Subject: "S", Text: "t", HTML: "<p>h</p>", Headers: map[string]string{"Reply-To": "r@example.com", "X-One": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(f.last)
	b = []byte(strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(string(b)))
	want := `{"ConfigurationSetName":"cs","Content":{"Simple":{"Body":{"Html":{"Charset":"UTF-8","Data":"<p>h</p>"},"Text":{"Charset":"UTF-8","Data":"t"}},"Headers":[{"Name":"X-One","Value":"1"}],"Subject":{"Charset":"UTF-8","Data":"S"}}},"Destination":{"BccAddresses":["d@example.com"],"CcAddresses":["c@example.com"],"ToAddresses":["b@example.com"]},"FromEmailAddress":"A <a@example.com>","ReplyToAddresses":["r@example.com"]}`
	if string(b) != want {
		t.Fatalf("payload:\n got %s\nwant %s", b, want)
	}
}

func TestAttachmentsSendRawMIME(t *testing.T) {
	f := newFake(t)
	m := f.mailer()
	m.now = func() time.Time { return time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC) }
	err := m.Send(context.Background(), mail.Message{
		From: "a@example.com", To: []string{"b@example.com"}, BCC: []string{"secret@example.com"},
		Subject: "Invoice", Text: "see attached", HTML: "<p>see attached</p>",
		Headers:     map[string]string{"Reply-To": "r@example.com"},
		Attachments: []mail.Attachment{{Filename: "a.pdf", ContentType: "application/pdf", Data: []byte("%PDF-1.4 data")}, {Filename: "b.bin", Data: []byte{0xff, 0x00}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	content := f.last["Content"].(map[string]any)
	if _, simple := content["Simple"]; simple {
		t.Fatal("attachments must use Raw content")
	}
	if _, has := f.last["ReplyToAddresses"]; has {
		t.Fatal("raw messages carry Reply-To in the MIME headers")
	}
	dest := f.last["Destination"].(map[string]any)
	if fmt.Sprint(dest["BccAddresses"]) != "[secret@example.com]" {
		t.Fatalf("destination = %v", dest)
	}
	var wire struct{ Data []byte }
	rawJSON, _ := json.Marshal(map[string]any{"Data": content["Raw"].(map[string]any)["Data"]})
	if err := json.Unmarshal(rawJSON, &wire); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire.Data), "secret@example.com") {
		t.Fatal("Bcc leaked into the MIME headers")
	}
	msg, err := netmail.ReadMessage(strings.NewReader(string(wire.Data)))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("Reply-To") != "r@example.com" || msg.Header.Get("Subject") != "Invoice" {
		t.Fatalf("headers: %v", msg.Header)
	}
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" {
		t.Fatalf("content type %q %v", mt, err)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	var names []string
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(p)
		if fn := p.FileName(); fn != "" {
			names = append(names, fn+":"+p.Header.Get("Content-Type"))
			if fn == "a.pdf" && !strings.Contains(string(b), "JVBERi0xLjQgZGF0YQ") {
				t.Errorf("a.pdf body = %q", b)
			}
		} else if !strings.HasPrefix(p.Header.Get("Content-Type"), "multipart/alternative") {
			t.Errorf("first part is %q", p.Header.Get("Content-Type"))
		}
	}
	if fmt.Sprint(names) != "[a.pdf:application/pdf b.bin:application/octet-stream]" {
		t.Fatalf("attachments = %v", names)
	}
}

func TestInvalidAttachmentsAreRejectedBeforeAnyRequest(t *testing.T) {
	f := newFake(t)
	for _, a := range []mail.Attachment{{Filename: "", Data: []byte("x")}, {Filename: "a\r\nBcc: x", Data: []byte("x")}, {Filename: "a.txt", ContentType: "not a type", Data: []byte("x")}} {
		err := f.mailer().Send(context.Background(), mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "t", Attachments: []mail.Attachment{a}})
		if !errors.Is(err, mail.ErrInvalidMessage) {
			t.Errorf("%+v: err = %v", a, err)
		}
	}
	if f.last != nil {
		t.Fatal("an invalid message reached SES")
	}
}

func TestSessionTokenIsSigned(t *testing.T) {
	f := newFake(t)
	m := f.mailer(SessionToken("tok-9"))
	if err := m.Send(context.Background(), mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "t"}); err != nil {
		t.Fatal(err)
	}
	if f.hdr.Get("X-Amz-Security-Token") != "tok-9" || !strings.Contains(f.hdr.Get("Authorization"), "x-amz-security-token") {
		t.Fatalf("headers %v", f.hdr)
	}
}

func TestAPIErrorIsNotSent(t *testing.T) {
	f := newFake(t)
	f.status = 400
	err := f.mailer().Send(context.Background(), mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "t"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 400 || ae.Type != "BadRequestException" || !strings.Contains(ae.Message, "not verified") {
		t.Fatalf("err = %v", err)
	}
	if !errors.Is(err, mail.ErrNotSent) {
		t.Fatalf("want NotSent, got %v", err)
	}
	if strings.Contains(err.Error(), testSecret) {
		t.Fatal("secret leaked")
	}
}

func TestServerErrorAndTimeoutAreUncertain(t *testing.T) {
	for _, status := range []int{408, 500, 502, 503, 504} {
		f := newFake(t)
		f.status = status
		err := f.mailer().Send(context.Background(), mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "t"})
		var de *mail.DeliveryError
		if errors.Is(err, mail.ErrNotSent) || !errors.As(err, &de) || de.State != mail.DeliveryUncertain {
			t.Errorf("status %d: %v", status, err)
		}
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != status {
			t.Errorf("status %d: APIError lost: %v", status, err)
		}
	}
}

func Test4xxIsNotSent(t *testing.T) {
	for _, status := range []int{400, 403, 429} {
		f := newFake(t)
		f.status = status
		err := f.mailer().Send(context.Background(), mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "t"})
		if !errors.Is(err, mail.ErrNotSent) {
			t.Errorf("status %d: %v", status, err)
		}
	}
}

func clearAWSEnv(t *testing.T) {
	t.Helper()

	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", "AWS_EC2_METADATA_DISABLED", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(k, "")
	}
}

func TestMissingCredentialsIsNotSent(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	f := newFake(t)
	m := New(Endpoint(f.srv.URL), HTTPClient(f.srv.Client()))
	err := m.Send(context.Background(), mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "t"})
	if !errors.Is(err, ErrNoCredentials) || !errors.Is(err, mail.ErrNotSent) {
		t.Fatalf("err = %v", err)
	}
}

func TestRedirectFailsClosed(t *testing.T) {
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer target.Close()
	srv := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	err := New(Endpoint(srv.URL), Credentials(testAccess, testSecret)).Send(context.Background(), mail.Message{From: "a@example.com", To: []string{"b@example.com"}, Text: "t"})
	if !errors.Is(err, mail.ErrNotSent) || hits != 0 {
		t.Fatalf("err = %v hits = %d", err, hits)
	}
}

func TestDescribeRedactsCredentials(t *testing.T) {
	clearAWSEnv(t)
	d := New(Region("eu-west-1"), Credentials(testAccess, testSecret), SessionToken("tok")).Describe()
	if d.Provider != "mail.ses" || d.Settings["region"] != "eu-west-1" || d.Settings["endpoint"] != "https://email.eu-west-1.amazonaws.com" {
		t.Fatalf("%+v", d)
	}
	for k, v := range d.Settings {
		if strings.Contains(v, testSecret) || strings.Contains(v, testAccess) || v == "tok" {
			t.Fatalf("%s leaks: %q", k, v)
		}
	}
}

func TestRegionFromEnv(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv("AWS_REGION", "ap-south-1")
	if New().region != "ap-south-1" {
		t.Fatal("AWS_REGION ignored")
	}
}

func TestContainerCredentials(t *testing.T) {
	clearAWSEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"AccessKeyId":"AK","SecretAccessKey":"SK","Token":"TK"}`)
	}))
	defer srv.Close()
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", srv.URL)
	c, err := ContainerCredentials(nil).Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "AK" || c.SessionToken != "TK" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestEnvAndIMDSCredentials(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AK")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SK")
	t.Setenv("AWS_SESSION_TOKEN", "ST")
	c, err := EnvCredentials().Retrieve(context.Background())
	if err != nil || c.SessionToken != "ST" {
		t.Fatalf("%+v %v", c, err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest/api/token":
			fmt.Fprint(w, "t")
		case "/latest/meta-data/iam/security-credentials/":
			fmt.Fprint(w, "role")
		default:
			if r.Header.Get("X-aws-ec2-metadata-token") != "t" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `{"AccessKeyId":"IAK","SecretAccessKey":"ISK","Token":"ITK"}`)
		}
	}))
	defer srv.Close()
	c, err = IMDSCredentials(srv.URL, nil).Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "IAK" || c.SessionToken != "ITK" {
		t.Fatalf("%+v %v", c, err)
	}
}
