package sns_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/pubsub/pubsubtest"
	"github.com/fletchhq/fletch/pubsub/sns"
	_ "modernc.org/sqlite"
)

type env struct {
	b    *sns.Broker
	sns  *fakeSNS
	sqs  *fakeSQS
	aws  *awsHosts
	hook *httptest.Server
}

func newEnv(t *testing.T, opts ...sns.Option) *env {
	t.Helper()
	e := &env{sqs: newFakeSQS(t), aws: &awsHosts{}}
	e.sns = newFakeSNS(t, e.sqs)
	e.b = sns.New(e.sns.client(), append([]sns.Option{
		sns.WithSQS(e.sqs.client()),
		sns.WithTopicResolver(arnOf),
		sns.WithTopicFromARN(topicOfARN),
		sns.WithQueueResolver(func(topic, group string) (string, error) { return e.sns.queueFor(topic, group), nil }),
		sns.WithHTTPClient(e.aws.client(t)),
		sns.WithWebhookRoots(rootPool(t)),
		sns.WithWaitTime(time.Second),
		sns.WithRetryDelay(time.Second),
	}, opts...)...)
	e.hook = httptest.NewServer(e.b.WebhookHandler())
	e.sns.addHook(e.hook.URL)
	t.Cleanup(func() {
		e.b.Close()
		e.hook.Close()
	})
	return e
}

func TestConformance(t *testing.T) {
	pubsubtest.RunDriverSuite(t, func(t *testing.T) pubsub.Broker {
		t.Helper()
		return newEnv(t).b
	})
}

func openSQLite(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "app.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestConformanceThroughOutbox runs the suite on a Bus whose PublishTx goes
// through a SQLite outbox, so the transactional cases run against SNS.
func TestConformanceThroughOutbox(t *testing.T) {
	db := openSQLite(t)
	pubsubtest.RunDriverSuite(t, func(t *testing.T) pubsub.Broker {
		t.Helper()

		bus := pubsub.NewBus(newEnv(t).b, pubsub.WithOutbox(db, pubsub.WithOutboxInterval(20*time.Millisecond)))
		t.Cleanup(func() { bus.Close() })
		return bus
	}, pubsubtest.WithTx(func(t *testing.T, _ pubsub.Broker) (any, func() error, func() error) {
		t.Helper()

		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		return tx, tx.Commit, tx.Rollback
	}))
}

// The second PublishTx of a transaction sees the table the first one
// created; once that transaction rolls back the table is gone, and the next
// transaction must create it again.
func TestOutboxFirstUseRolledBackCreatesTableAgain(t *testing.T) {
	db := openSQLite(t)
	ctx := context.Background()
	broker := pubsub.Memory()
	ch := make(chan string, 4)
	c, _ := pubsub.SubscribeRaw(ctx, broker, "ob", func(_ context.Context, m *pubsub.RawMessage) error { ch <- string(m.Payload); return nil })
	defer c()
	bus := pubsub.NewBus(broker, pubsub.WithOutbox(db, pubsub.WithOutboxInterval(20*time.Millisecond)))
	defer bus.Close()

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"one", "two"} {
		if err := pubsub.PublishRawTx(ctx, bus, tx, "ob", []byte(p)); err != nil {
			t.Fatalf("PublishTx(%s): %v", p, err)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := pubsub.PublishRawTx(ctx, bus, tx, "ob", []byte("three")); err != nil {
		t.Fatalf("PublishTx after a rolled-back first use: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if got != "three" {
			t.Fatalf("relayed %q, want three", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("outbox row was not relayed")
	}
	select {
	case got := <-ch:
		t.Fatalf("relayed rolled-back message %q", got)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestOutboxPublishTxEndToEnd(t *testing.T) {
	e := newEnv(t)
	db := openSQLite(t)
	bus := pubsub.NewBus(e.b, pubsub.WithOutbox(db, pubsub.WithOutboxInterval(time.Hour)))
	defer bus.Close()
	ctx := context.Background()
	type paid struct{ Order int }
	topic := pubsub.NewTopic[paid]("orders.paid")
	got := make(chan *pubsub.Message[paid], 4)
	cancel, err := pubsub.Subscribe(ctx, bus, topic, func(_ context.Context, m *pubsub.Message[paid]) error {
		got <- m
		return nil
	}, pubsub.WithGroup("billing"))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	tx, _ := db.Begin()
	if err := pubsub.PublishTx(ctx, bus, tx, topic, paid{1}); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	tx, _ = db.Begin()
	if err := pubsub.PublishTx(ctx, bus, tx, topic, paid{2}, pubsub.WithMeta("tenant", "acme")); err != nil {
		t.Fatal(err)
	}
	if n, err := bus.RelayOutbox(ctx); err != nil || n != 0 {
		t.Fatalf("relayed %d rows before commit (%v)", n, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	e.sns.mu.Lock()
	e.sns.failNext = true
	e.sns.mu.Unlock()
	if n, err := bus.RelayOutbox(ctx); err == nil || n != 0 {
		t.Fatalf("relay with SNS down: %d, %v", n, err)
	}
	if n, err := bus.RelayOutbox(ctx); err != nil || n != 1 {
		t.Fatalf("relay: %d, %v", n, err)
	}
	select {
	case m := <-got:
		if m.Data.Order != 2 || m.Meta["tenant"] != "acme" || m.Group != "billing" {
			t.Fatalf("got %+v", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("committed message did not arrive")
	}
	if n := len(e.sns.publishes()); n != 2 {
		t.Fatalf("SNS saw %d publishes, want the failed try and the success", n)
	}
	if n, _ := bus.RelayOutbox(ctx); n != 0 {
		t.Fatalf("relayed %d rows twice", n)
	}
}

func TestPublishMapsAttributesAndFIFO(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	err := pubsub.PublishRaw(ctx, e.b, "orders.fifo", []byte(`{"a":1}`),
		pubsub.WithMeta("tenant", "acme"), pubsub.WithGroupID("order-7"), pubsub.WithDedupID("evt-7"), pubsub.WithID("id-7"), pubsub.WithTrace("tr"))
	if err != nil {
		t.Fatal(err)
	}
	p := e.sns.publishes()[0]
	arn, _ := arnOf("orders.fifo")
	if p.Get("TopicArn") != arn || p.Get("Message") != `{"a":1}` || p.Get("MessageGroupId") != "order-7" || p.Get("MessageDeduplicationId") != "evt-7" {
		t.Fatalf("publish %v", p)
	}
	attrs := map[string]string{}
	for i := 1; p.Get("MessageAttributes.entry."+strconv.Itoa(i)+".Name") != ""; i++ {
		k := "MessageAttributes.entry." + strconv.Itoa(i)
		if p.Get(k+".Value.DataType") != "String" {
			t.Fatalf("attribute %s has type %s", p.Get(k+".Name"), p.Get(k+".Value.DataType"))
		}
		attrs[p.Get(k+".Name")] = p.Get(k + ".Value.StringValue")
	}
	var envl map[string]any
	if err := json.Unmarshal([]byte(attrs[sns.EnvelopeAttribute]), &envl); err != nil || envl["id"] != "id-7" || envl["topic"] != "orders.fifo" || envl["trace"] != "tr" {
		t.Fatalf("envelope %q (%v)", attrs[sns.EnvelopeAttribute], err)
	}
	if attrs["tenant"] != "acme" || len(attrs) != 2 {
		t.Fatalf("attributes %v", attrs)
	}

	many := []pubsub.PublishOption{}
	for i := range 10 {
		many = append(many, pubsub.WithMeta("k"+strconv.Itoa(i), "v"))
	}
	if err := pubsub.PublishRaw(ctx, e.b, "x", nil, many...); err == nil {
		t.Fatal("11 attributes accepted")
	}
	if err := pubsub.PublishRaw(ctx, e.b, "x", nil, pubsub.WithMeta("bad key", "v")); err == nil {
		t.Fatal("invalid attribute name accepted")
	}
	if err := pubsub.PublishRaw(ctx, e.b, "x", nil, pubsub.WithMeta("fletch", "v")); err == nil {
		t.Fatal("reserved attribute name accepted")
	}
	noARN := sns.New(e.sns.client())
	if err := pubsub.PublishRaw(ctx, noARN, "unmapped", nil); err == nil {
		t.Fatal("publish to an unmapped topic succeeded")
	}
}

func TestBinaryAndEmptyPayloadsRoundTrip(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	got := make(chan []byte, 2)
	cancel, err := pubsub.SubscribeRaw(ctx, e.b, "bin", func(_ context.Context, m *pubsub.RawMessage) error {
		got <- m.Payload
		return nil
	}, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	bin := []byte{0xff, 0x00, 0xfe, 'x'}
	for _, p := range [][]byte{bin, nil} {
		if err := pubsub.PublishRaw(ctx, e.b, "bin", p); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range [][]byte{bin, {}} {
		select {
		case p := <-got:
			if !bytes.Equal(p, want) {
				t.Fatalf("got %x want %x", p, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timeout")
		}
	}
}

func TestGroupsWithoutSQSAreUnsupported(t *testing.T) {
	b := sns.New(nil, sns.WithTopicARNs(map[string]string{"t": "arn:aws:sns:us-east-1:1:t"}))
	_, err := pubsub.SubscribeRaw(context.Background(), b, "t", func(context.Context, *pubsub.RawMessage) error { return nil }, pubsub.WithGroup("g"))
	if !errors.Is(err, pubsub.ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
	if d := b.Describe(); d.Provider != "pubsub.sns" || d.Settings["topics"] != "1" {
		t.Fatalf("%+v", d)
	}
}

func postJSON(t *testing.T, u string, n notification) *http.Response {
	t.Helper()
	body, _ := json.Marshal(n)
	res, err := http.Post(u, "text/plain", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res
}

func confirmation(subscribeURL string) notification {
	arn, _ := arnOf("orders")
	return notification{
		"Type": "SubscriptionConfirmation", "MessageId": "c-1", "Token": "tok", "TopicArn": arn,
		"Message": "You have chosen to subscribe", "SubscribeURL": subscribeURL,
		"Timestamp": stamp,
	}
}

// stamp is a signed Timestamp fresh enough for the webhook's replay window.
var stamp = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")

const subscribeURL = "https://sns.us-east-1.amazonaws.com/?Action=ConfirmSubscription&TopicArn=x&Token=tok"

func TestWebhookConfirmsSubscriptions(t *testing.T) {
	e := newEnv(t)
	for _, version := range []string{"1", "2"} {
		n := confirmation(subscribeURL)
		sign(t, n, version)
		if res := postJSON(t, e.hook.URL, n); res.StatusCode != 200 {
			t.Fatalf("v%s: %s", version, res.Status)
		}
	}
	confirms := 0
	for _, r := range e.aws.seen() {
		if strings.Contains(r, "Action=ConfirmSubscription") {
			confirms++
		}
	}
	if confirms != 2 {
		t.Fatalf("requests to AWS: %v", e.aws.seen())
	}

	manual := newEnv(t, sns.WithAutoConfirm(false))
	n := confirmation(subscribeURL)
	sign(t, n, "2")
	if res := postJSON(t, manual.hook.URL, n); res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	for _, r := range manual.aws.seen() {
		if strings.Contains(r, "ConfirmSubscription") {
			t.Fatal("confirmed with auto-confirm off")
		}
	}
}

func TestWebhookDeliversSignedNotifications(t *testing.T) {
	e := newEnv(t)
	got := make(chan *pubsub.RawMessage, 1)
	cancel, _ := e.b.Subscribe(context.Background(), "orders", func(_ context.Context, m *pubsub.RawMessage) error { got <- m; return nil })
	defer cancel()
	arn, _ := arnOf("orders")
	n := notification{
		"Type": "Notification", "MessageId": "n-1", "TopicArn": arn, "Subject": "hello", "Message": `{"from":"elsewhere"}`,
		"Timestamp": stamp,
	}
	sign(t, n, "2")
	if res := postJSON(t, e.hook.URL, n); res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	select {
	case m := <-got:
		want, _ := time.Parse(time.RFC3339Nano, stamp)
		if m.ID != "n-1" || m.Topic != "orders" || string(m.Payload) != `{"from":"elsewhere"}` || !m.PublishedAt.Equal(want) {
			t.Fatalf("got %+v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("notification without an envelope was not delivered")
	}
	if res, err := http.Get(e.hook.URL); err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %v %v", res, err)
	}
}

// TestWebhookRejectsForgeries: tampered or unsigned requests, certificate
// URLs that point anywhere but an SNS host (SSRF), unknown topics, and
// SubscribeURLs off AWS are refused, and nothing but the genuine
// certificate URL is ever fetched.
func TestWebhookRejectsForgeries(t *testing.T) {
	e := newEnv(t)
	delivered := make(chan struct{}, 8)
	cancel, _ := e.b.Subscribe(context.Background(), "orders", func(context.Context, *pubsub.RawMessage) error { delivered <- struct{}{}; return nil })
	defer cancel()
	arn, _ := arnOf("orders")
	notice := func() notification {
		return notification{"Type": "Notification", "MessageId": "f-1", "TopicArn": arn, "Message": "{}", "Timestamp": stamp}
	}
	for _, c := range []struct {
		name string
		make func() notification
		code int
	}{
		{"tampered message", func() notification { n := notice(); sign(t, n, "2"); n["Message"] = `{"evil":1}`; return n }, 403},
		{"tampered topic", func() notification {
			n := notice()
			sign(t, n, "2")
			other, _ := arnOf("other")
			n["TopicArn"] = other
			return n
		}, 403},
		{"unsupported version", func() notification { n := notice(); sign(t, n, "2"); n["SignatureVersion"] = "3"; return n }, 403},
		{"bad base64", func() notification { n := notice(); sign(t, n, "2"); n["Signature"] = "%%%"; return n }, 403},
		{"cert over http", func() notification {
			n := notice()
			n["SigningCertURL"] = strings.Replace(certURL, "https://", "http://", 1)
			sign(t, n, "2")
			return n
		}, 403},
		{"cert on another host", func() notification {
			n := notice()
			n["SigningCertURL"] = "https://evil.example.com/cert.pem"
			sign(t, n, "2")
			return n
		}, 403},
		{"cert on a lookalike host", func() notification {
			n := notice()
			n["SigningCertURL"] = "https://sns.us-east-1.amazonaws.com.evil.example/cert.pem"
			sign(t, n, "2")
			return n
		}, 403},
		{"cert host with userinfo", func() notification {
			n := notice()
			n["SigningCertURL"] = "https://sns.us-east-1.amazonaws.com@169.254.169.254/latest/meta-data.pem"
			sign(t, n, "2")
			return n
		}, 403},
		{"cert on another port", func() notification {
			n := notice()
			n["SigningCertURL"] = "https://sns.us-east-1.amazonaws.com:8443/cert.pem"
			sign(t, n, "2")
			return n
		}, 403},
		{"cert not a pem", func() notification {
			n := notice()
			n["SigningCertURL"] = "https://sns.us-east-1.amazonaws.com/?Action=ListTopics"
			sign(t, n, "2")
			return n
		}, 403},
		{"china host not allowed by default", func() notification {
			n := notice()
			n["SigningCertURL"] = "https://sns.cn-north-1.amazonaws.com.cn/cert.pem"
			sign(t, n, "2")
			return n
		}, 403},
		{"unknown topic", func() notification {
			n := notice()
			n["TopicArn"] = "arn:aws:sns:us-east-1:999999999999:attacker"
			sign(t, n, "2")
			return n
		}, 403},
		{"subscribe url off aws", func() notification {
			n := confirmation("https://evil.example.com/?Action=ConfirmSubscription")
			sign(t, n, "2")
			return n
		}, 502},
		{"subscribe url not a confirmation", func() notification {
			n := confirmation("https://sns.us-east-1.amazonaws.com/?Action=DeleteTopic")
			sign(t, n, "2")
			return n
		}, 502},
		{"unknown type", func() notification { n := notice(); n["Type"] = "Other"; sign(t, n, "2"); return n }, 403},
	} {
		t.Run(c.name, func(t *testing.T) {
			if res := postJSON(t, e.hook.URL, c.make()); res.StatusCode != c.code {
				t.Fatalf("status %s, want %d", res.Status, c.code)
			}
		})
	}
	select {
	case <-delivered:
		t.Fatal("a forged notification was delivered")
	case <-time.After(100 * time.Millisecond):
	}
	for _, r := range e.aws.seen() {
		if r != certURL {
			t.Fatalf("webhook requested %q", r)
		}
	}
	res, err := http.Post(e.hook.URL, "text/plain", strings.NewReader(strings.Repeat("x", 2<<20)))
	if err != nil || res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %v %v", res, err)
	}
}

func TestCertDomainsOptIn(t *testing.T) {
	e := newEnv(t, sns.WithCertDomains("amazonaws.com.cn"))
	arn, _ := arnOf("orders")
	n := notification{"Type": "Notification", "MessageId": "cn", "TopicArn": arn, "Message": "{}", "Timestamp": stamp,
		"SigningCertURL": "https://sns.cn-north-1.amazonaws.com.cn/cert.pem"}
	sign(t, n, "2")
	postJSON(t, e.hook.URL, n)
	seen := e.aws.seen()
	if len(seen) != 1 || seen[0] != "https://sns.cn-north-1.amazonaws.com.cn/cert.pem" {
		t.Fatalf("an allowed China host was not fetched: %v", seen)
	}
}

// TestWebhookIgnoresUnsignedAttributes: SNS does not sign message
// attributes, so attributes added to a signed notification, envelope
// included, must not reach Meta, Trace, or the ID.
func TestWebhookIgnoresUnsignedAttributes(t *testing.T) {
	e := newEnv(t)
	got := make(chan *pubsub.RawMessage, 4)
	cancel, _ := e.b.Subscribe(context.Background(), "orders", func(_ context.Context, m *pubsub.RawMessage) error { got <- m; return nil })
	defer cancel()
	arn, _ := arnOf("orders")
	attrs := map[string]any{
		"source":              map[string]string{"Type": "String", "Value": "injected"},
		sns.EnvelopeAttribute: map[string]string{"Type": "String", "Value": `{"id":"forged","topic":"orders","trace":"00-forged-01","published_at":"2020-01-01T00:00:00Z","enc":"empty"}`},
	}
	for _, c := range []struct {
		name    string
		subject any
	}{
		{"no subject", nil},
		{"plain subject", "hello"},
		{"digest of other attributes", "fletch-attrs:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
	} {
		n := notification{"Type": "Notification", "MessageId": "n-" + c.name, "TopicArn": arn, "Message": "body", "Timestamp": stamp, "MessageAttributes": attrs}
		if c.subject != nil {
			n["Subject"] = c.subject
		}
		sign(t, n, "2")
		if res := postJSON(t, e.hook.URL, n); res.StatusCode != 200 {
			t.Fatalf("%s: %s", c.name, res.Status)
		}
		m := recv(t, got)
		if len(m.Meta) != 0 || m.Trace != "" || m.ID != "n-"+c.name || string(m.Payload) != "body" || m.PublishedAt.Format("2006-01-02T15:04:05.000Z") != stamp {
			t.Fatalf("%s: unsigned attributes were trusted: %+v", c.name, m)
		}
	}

	// Attributes this broker published are bound to the signed Subject and
	// come through; changing one after signing drops them all.
	if err := pubsub.PublishRaw(context.Background(), e.b, "orders", []byte("ok"), pubsub.WithMeta("tenant", "acme"), pubsub.WithTrace("tr-1"), pubsub.WithID("id-1")); err != nil {
		t.Fatal(err)
	}
	if m := recv(t, got); m.Meta["tenant"] != "acme" || m.Trace != "tr-1" || m.ID != "id-1" {
		t.Fatalf("bound attributes lost: %+v", m)
	}
	p := e.sns.publishes()[0]
	n := notification{"Type": "Notification", "MessageId": "replay", "TopicArn": arn, "Message": "ok", "Timestamp": stamp, "Subject": p.Get("Subject"),
		"MessageAttributes": map[string]any{"tenant": map[string]string{"Type": "String", "Value": "evil"}}}
	sign(t, n, "2")
	postJSON(t, e.hook.URL, n)
	if m := recv(t, got); len(m.Meta) != 0 || m.ID != "replay" {
		t.Fatalf("tampered attributes were trusted: %+v", m)
	}
}

// hostile answers the webhook's AWS requests with whatever serve returns.
func hostile(serve func(r *http.Request) (int, http.Header, []byte), seen *[]string, mu *sync.Mutex) *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		*seen = append(*seen, r.URL.String())
		mu.Unlock()
		code, h, body := serve(r)
		if h == nil {
			h = http.Header{}
		}
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(bytes.NewReader(body)), Header: h, Request: r}, nil
	})}
}

func TestWebhookRefusesRedirects(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	_, certPEM := signingCert(t)
	client := hostile(func(r *http.Request) (int, http.Header, []byte) {
		if r.URL.Host == "evil.example.com" {
			if strings.HasSuffix(r.URL.Path, ".pem") {
				return 200, nil, certPEM
			}
			return 200, nil, nil
		}
		return http.StatusFound, http.Header{"Location": {"https://evil.example.com" + r.URL.Path}}, nil
	}, &seen, &mu)
	e := newEnv(t, sns.WithHTTPClient(client))
	arn, _ := arnOf("orders")
	n := notification{"Type": "Notification", "MessageId": "r", "TopicArn": arn, "Message": "{}", "Timestamp": stamp}
	sign(t, n, "2")
	if res := postJSON(t, e.hook.URL, n); res.StatusCode != 403 {
		t.Fatalf("cert redirect: %s", res.Status)
	}
	c := confirmation(subscribeURL)
	sign(t, c, "2")
	if res := postJSON(t, e.hook.URL, c); res.StatusCode != 403 && res.StatusCode != 502 {
		t.Fatalf("subscribe redirect: %s", res.Status)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, u := range seen {
		if strings.Contains(u, "evil.example.com") {
			t.Fatalf("followed a redirect to %s", u)
		}
	}
	if len(seen) == 0 {
		t.Fatal("no request made")
	}
}

func TestWebhookConfirmRefusesRedirect(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	_, certPEM := signingCert(t)
	client := hostile(func(r *http.Request) (int, http.Header, []byte) {
		if strings.HasSuffix(r.URL.Path, ".pem") {
			return 200, nil, certPEM
		}
		if r.URL.Host == "evil.example.com" {
			return 200, nil, nil
		}
		return http.StatusFound, http.Header{"Location": {"https://evil.example.com/"}}, nil
	}, &seen, &mu)
	e := newEnv(t, sns.WithHTTPClient(client))
	c := confirmation(subscribeURL)
	sign(t, c, "2")
	if res := postJSON(t, e.hook.URL, c); res.StatusCode != 502 {
		t.Fatalf("status %s, want 502", res.Status)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, u := range seen {
		if strings.Contains(u, "evil.example.com") {
			t.Fatalf("followed a redirect to %s", u)
		}
	}
}

func TestWebhookRejectsUntrustedCertificates(t *testing.T) {
	selfKey := mustKey()
	selfPEM := pemOf(newCert("sns.amazonaws.com", false, selfKey, nil, nil))
	arn, _ := arnOf("orders")
	for _, c := range []struct {
		name string
		opts []sns.Option
	}{
		{"self-signed, test roots", []sns.Option{sns.WithWebhookRoots(rootPool(t))}},
		{"self-signed, system roots", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var seen []string
			client := hostile(func(*http.Request) (int, http.Header, []byte) { return 200, nil, selfPEM }, &seen, &mu)
			e := newEnv(t, append([]sns.Option{sns.WithHTTPClient(client)}, c.opts...)...)
			if c.opts == nil {
				e.b = sns.New(nil, sns.WithTopicResolver(arnOf), sns.WithTopicFromARN(topicOfARN), sns.WithHTTPClient(client))
				t.Cleanup(func() { e.b.Close() })
				e.hook.Config.Handler = e.b.WebhookHandler()
			}
			n := notification{"Type": "Notification", "MessageId": "u", "TopicArn": arn, "Message": "{}", "Timestamp": stamp}
			signWith(t, selfKey, n, "2")
			if res := postJSON(t, e.hook.URL, n); res.StatusCode != 403 {
				t.Fatalf("status %s, want 403", res.Status)
			}
		})
	}
}

func TestWebhookChainsThroughIntermediates(t *testing.T) {
	signingCert(t)
	interKey := mustKey()
	inter := newCert("Test Intermediate", true, interKey, caCert, caKey)
	const aia = "http://crt.r2m01.amazontrust.com/r2m01.cer"
	leafKey := mustKey()
	leaf := newCert("sns.amazonaws.com", false, leafKey, inter, interKey, aia)
	arn, _ := arnOf("orders")
	for _, c := range []struct {
		name    string
		served  []byte
		aiaBody []byte
		want    int
	}{
		{"bundled intermediate", pemOf(leaf, inter), nil, 200},
		{"issuer from AIA", pemOf(leaf), inter.Raw, 200},
		{"no way to the root", pemOf(leaf), nil, 403},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var seen []string
			client := hostile(func(r *http.Request) (int, http.Header, []byte) {
				if r.URL.String() == aia {
					if c.aiaBody == nil {
						return 404, nil, nil
					}
					return 200, nil, c.aiaBody
				}
				return 200, nil, c.served
			}, &seen, &mu)
			e := newEnv(t, sns.WithHTTPClient(client))
			got := make(chan struct{}, 1)
			cancel, _ := e.b.Subscribe(context.Background(), "orders", func(context.Context, *pubsub.RawMessage) error { got <- struct{}{}; return nil })
			defer cancel()
			n := notification{"Type": "Notification", "MessageId": "i", "TopicArn": arn, "Message": "{}", "Timestamp": stamp}
			signWith(t, leafKey, n, "2")
			if res := postJSON(t, e.hook.URL, n); res.StatusCode != c.want {
				t.Fatalf("status %s, want %d", res.Status, c.want)
			}
			if c.want == 200 {
				recv(t, got)
			}
		})
	}
}

func TestWebhookRejectsBadURLs(t *testing.T) {
	e := newEnv(t)
	arn, _ := arnOf("orders")
	for _, u := range []string{
		"https://sns.us-east-1.amazonaws.com/../etc/cert.pem",
		"https://sns.us-east-1.amazonaws.com/a/../cert.pem",
		"https://sns.us-east-1.amazonaws.com/%2e%2e/cert.pem",
		"https://sns.us-east-1.amazonaws.com/dir/cert.pem",
		"https://sns.us-east-1.amazonaws.com/cert.pem?x=1",
		"https://sns.us-east-1.amazonaws.com/cert.pem#frag",
		"https://sns.us-east-1.amazonaws.com/cert.txt",
		"https://sns.us-east-1.amazonaws.com/.pem/x",
	} {
		n := notification{"Type": "Notification", "MessageId": "b", "TopicArn": arn, "Message": "{}", "Timestamp": stamp, "SigningCertURL": u}
		sign(t, n, "2")
		if res := postJSON(t, e.hook.URL, n); res.StatusCode != 403 {
			t.Fatalf("cert %s: %s", u, res.Status)
		}
	}
	for _, u := range []string{
		"https://sns.us-east-1.amazonaws.com/../?Action=ConfirmSubscription",
		"https://sns.us-east-1.amazonaws.com/other?Action=ConfirmSubscription",
		"https://sns.us-east-1.amazonaws.com/?Action=ConfirmSubscription#x",
		"http://sns.us-east-1.amazonaws.com/?Action=ConfirmSubscription",
	} {
		c := confirmation(u)
		sign(t, c, "2")
		if res := postJSON(t, e.hook.URL, c); res.StatusCode != 502 {
			t.Fatalf("subscribe %s: %s", u, res.Status)
		}
	}
	for _, r := range e.aws.seen() {
		if r != certURL {
			t.Fatalf("webhook requested %q", r)
		}
	}
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}
