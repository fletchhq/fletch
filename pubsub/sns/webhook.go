package sns

import (
	"context"
	"crypto"
	"crypto/rsa"
	_ "crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/pubsub"
)

const (
	maxWebhookBody = 1 << 20
	maxCertBody    = 64 << 10
	// DefaultWebhookMaxAge is how old a notification's signed Timestamp may
	// be before the webhook refuses it as a replay.
	DefaultWebhookMaxAge = time.Hour
	// webhookClockSkew is how far ahead of this host's clock a Timestamp
	// may be.
	webhookClockSkew = 5 * time.Minute
	// seenMessageIDs bounds how many delivered MessageIds the webhook
	// remembers to drop repeats.
	seenMessageIDs = 10_000
)

type webhookConfig struct {
	client      *http.Client
	domains     []string
	autoConfirm bool
	// roots verifies signing certificates; nil means the system roots.
	roots *x509.CertPool

	maxAge time.Duration

	mu    sync.Mutex
	certs map[string]*rsa.PublicKey
	seen  seenIDs
}

// seenIDs remembers the last seenMessageIDs MessageIds, oldest evicted
// first.
type seenIDs struct {
	set  map[string]struct{}
	ring []string
	next int
}

// add records id and reports whether it was new.
func (s *seenIDs) add(id string) bool {
	if _, ok := s.set[id]; ok {
		return false
	}
	if s.set == nil {
		s.set = map[string]struct{}{}
		s.ring = make([]string, seenMessageIDs)
	}
	if old := s.ring[s.next]; old != "" {
		delete(s.set, old)
	}
	s.ring[s.next] = id
	s.next = (s.next + 1) % len(s.ring)
	s.set[id] = struct{}{}
	return true
}

func errNoRedirects(*http.Request, []*http.Request) error {
	return errors.New("sns: redirects are not allowed")
}

// noRedirects returns a copy of c that refuses redirects, so a response
// can never send the webhook to a host the URL checks did not approve.
func noRedirects(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = errNoRedirects
	return &cp
}

func defaultWebhookConfig() webhookConfig {
	return webhookConfig{
		client:      noRedirects(&http.Client{Timeout: 10 * time.Second}),
		domains:     []string{"amazonaws.com"},
		autoConfirm: true,
		maxAge:      DefaultWebhookMaxAge,
		certs:       map[string]*rsa.PublicKey{},
	}
}

// WithWebhookMaxAge sets how old a signed Timestamp may be before the
// webhook refuses the request as a replay. Default DefaultWebhookMaxAge;
// raise it for a delivery policy that retries for longer.
func WithWebhookMaxAge(d time.Duration) Option {
	return func(b *Broker) {
		if d > 0 {
			b.hook.maxAge = d
		}
	}
}

// WithHTTPClient sets the client the webhook fetches signing certificates
// and confirms subscriptions with. Default: a client with a 10s timeout.
// The webhook uses a copy of c that refuses redirects.
func WithHTTPClient(c *http.Client) Option {
	return func(b *Broker) {
		if c != nil {
			b.hook.client = noRedirects(c)
		}
	}
}

// WithWebhookRoots sets the certificate authorities a signing certificate
// must chain to. Default: the system roots, which hold the Amazon roots.
func WithWebhookRoots(pool *x509.CertPool) Option {
	return func(b *Broker) { b.hook.roots = pool }
}

// WithCertDomains adds domains whose sns.<region>.<domain> hosts may serve
// signing certificates and subscription confirmations, such as
// "amazonaws.com.cn" for the China regions. "amazonaws.com" is always
// allowed.
func WithCertDomains(domains ...string) Option {
	return func(b *Broker) { b.hook.domains = append(b.hook.domains, domains...) }
}

// WithAutoConfirm sets whether the webhook confirms subscription requests
// by visiting their SubscribeURL. Default true.
func WithAutoConfirm(on bool) Option { return func(b *Broker) { b.hook.autoConfirm = on } }

// WebhookHandler returns the HTTPS endpoint for SNS subscriptions. It
// verifies each request's signature against the AWS certificate it names,
// accepts only topics the broker maps (WithTopicARNs, WithTopicFromARN),
// confirms subscriptions, and hands notifications to Subscribe's
// subscribers.
func (b *Broker) WebhookHandler() http.Handler {
	return http.HandlerFunc(b.serveWebhook)
}

func (b *Broker) serveWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookBody {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var n snsNotification
	if err := json.Unmarshal(body, &n); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	topic, ok := b.topicOf(n.TopicArn)
	if !ok {
		slog.Default().Warn("pubsub/sns: rejected webhook request for an unknown topic", "topic_arn", n.TopicArn)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := b.verify(r.Context(), &n); err != nil {
		slog.Default().Warn("pubsub/sns: rejected webhook request", "type", n.Type, "topic_arn", n.TopicArn, "error", err)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := b.checkFresh(n.Timestamp); err != nil {
		slog.Default().Warn("pubsub/sns: rejected webhook request", "type", n.Type, "topic_arn", n.TopicArn, "message_id", n.MessageID, "error", err)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch n.Type {
	case "SubscriptionConfirmation":
		if !b.hook.autoConfirm {
			slog.Default().Info("pubsub/sns: subscription awaiting manual confirmation", "topic_arn", n.TopicArn)
			return
		}
		if err := b.confirm(r.Context(), n.SubscribeURL); err != nil {
			slog.Default().Error("pubsub/sns: confirming subscription failed", "topic_arn", n.TopicArn, "error", err)
			http.Error(w, "confirmation failed", http.StatusBadGateway)
		}
	case "UnsubscribeConfirmation":
		slog.Default().Info("pubsub/sns: subscription removed", "topic_arn", n.TopicArn)
	case "Notification":
		msg, err := b.decodeWebhook(&n)
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		b.hook.mu.Lock()
		fresh := b.hook.seen.add(n.TopicArn + "\x00" + n.MessageID)
		b.hook.mu.Unlock()
		if !fresh {
			slog.Default().Info("pubsub/sns: dropped repeated notification", "topic_arn", n.TopicArn, "message_id", n.MessageID)
			return
		}
		msg.Topic = topic
		b.dispatch(msg)
	}
}

// checkFresh refuses a signed Timestamp older than the max age or further
// ahead than the clock skew allows, so a captured request cannot be
// replayed later.
func (b *Broker) checkFresh(ts string) error {
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return fmt.Errorf("bad Timestamp %q", ts)
	}
	now := time.Now()
	if now.Sub(at) > b.hook.maxAge {
		return fmt.Errorf("timestamp %s is older than %s", ts, b.hook.maxAge)
	}
	if at.Sub(now) > webhookClockSkew {
		return fmt.Errorf("timestamp %s is in the future", ts)
	}
	return nil
}

// stringToSign builds the canonical text SNS signs.
func stringToSign(n *snsNotification) ([]byte, error) {
	var keys []string
	switch n.Type {
	case "Notification":
		keys = []string{"Message", "MessageId", "Subject", "Timestamp", "TopicArn", "Type"}
	case "SubscriptionConfirmation", "UnsubscribeConfirmation":
		keys = []string{"Message", "MessageId", "SubscribeURL", "Timestamp", "Token", "TopicArn", "Type"}
	default:
		return nil, fmt.Errorf("unknown message type %q", n.Type)
	}
	vals := map[string]string{
		"Message": n.Message, "MessageId": n.MessageID, "SubscribeURL": n.SubscribeURL,
		"Timestamp": n.Timestamp, "Token": n.Token, "TopicArn": n.TopicArn, "Type": n.Type,
	}
	var sb strings.Builder
	for _, k := range keys {
		if k == "Subject" {
			if n.Subject == nil {
				continue
			}
			vals[k] = *n.Subject
		}
		sb.WriteString(k + "\n" + vals[k] + "\n")
	}
	return []byte(sb.String()), nil
}

func (b *Broker) verify(ctx context.Context, n *snsNotification) error {
	var h crypto.Hash
	switch n.SignatureVersion {
	case "1":
		h = crypto.SHA1
	case "2":
		h = crypto.SHA256
	default:
		return fmt.Errorf("unsupported SignatureVersion %q", n.SignatureVersion)
	}
	text, err := stringToSign(n)
	if err != nil {
		return err
	}
	sig, err := base64.StdEncoding.DecodeString(n.Signature)
	if err != nil {
		return errors.New("signature is not base64")
	}
	if err := b.checkCertURL(n.SigningCertURL); err != nil {
		return fmt.Errorf("SigningCertURL: %w", err)
	}
	key, err := b.signingKey(ctx, n.SigningCertURL)
	if err != nil {
		return err
	}
	digest := h.New()
	digest.Write(text)
	if err := rsa.VerifyPKCS1v15(key, h, digest.Sum(nil), sig); err != nil {
		return errors.New("bad signature")
	}
	return nil
}

// checkAWSURL accepts only https://sns.<region>.<allowed domain>/ URLs,
// so a forged message cannot make the webhook fetch anything else.
func (b *Broker) checkAWSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("not a URL")
	}
	if u.Scheme != "https" || u.User != nil || u.Opaque != "" || (u.Port() != "" && u.Port() != "443") {
		return fmt.Errorf("%q is not a plain https URL", u.Redacted())
	}
	if u.Fragment != "" || u.RawPath != "" || strings.Contains(u.Path, "..") || (u.Path != "" && path.Clean(u.Path) != u.Path) {
		return fmt.Errorf("%q has an unclean path", u.Redacted())
	}
	host := strings.ToLower(u.Hostname())
	for _, d := range b.hook.domains {
		re := `^sns\.[a-z0-9-]+\.` + regexp.QuoteMeta(strings.ToLower(d)) + `$`
		if ok, _ := regexp.MatchString(re, host); ok {
			return nil
		}
	}
	return fmt.Errorf("host %q is not an SNS endpoint", host)
}

var certPathRE = regexp.MustCompile(`^/[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*\.pem$`)

// checkCertURL accepts an SNS host URL naming one .pem file at the root,
// with no query.
func (b *Broker) checkCertURL(raw string) error {
	if err := b.checkAWSURL(raw); err != nil {
		return err
	}
	u, _ := url.Parse(raw)
	if u.RawQuery != "" || u.ForceQuery || !certPathRE.MatchString(u.Path) {
		return errors.New("not a .pem file at the root of the host")
	}
	return nil
}

func (b *Broker) get(ctx context.Context, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	res, err := b.hook.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, limit))
}

// issuerHostRE limits the issuer certificates the webhook downloads (the
// leaf's Authority Information Access URL) to Amazon Trust Services.
var issuerHostRE = regexp.MustCompile(`^([a-z0-9-]+\.)*amazontrust\.com$`)

// parseCerts reads every certificate in PEM text, or one DER certificate.
func parseCerts(raw []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	rest := raw
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, errors.New("not a PEM certificate")
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		c, err := x509.ParseCertificate(raw)
		if err != nil {
			return nil, errors.New("not a certificate")
		}
		out = append(out, c)
	}
	return out, nil
}

// verifyChain checks that leaf chains to the trusted roots, through the
// intermediates sent with it, or else through its issuer fetched from an
// Amazon Trust Services AIA URL.
func (b *Broker) verifyChain(ctx context.Context, leaf *x509.Certificate, extra []*x509.Certificate) error {
	inter := x509.NewCertPool()
	for _, c := range extra {
		inter.AddCert(c)
	}
	opts := x509.VerifyOptions{Roots: b.hook.roots, Intermediates: inter, CurrentTime: time.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}
	_, err := leaf.Verify(opts)
	if err == nil {
		return nil
	}
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		return err
	}
	for _, aia := range leaf.IssuingCertificateURL {
		u, perr := url.Parse(aia)
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || !issuerHostRE.MatchString(strings.ToLower(u.Hostname())) {
			continue
		}
		raw, ferr := b.get(ctx, aia, maxCertBody)
		if ferr != nil {
			continue
		}
		certs, perr := parseCerts(raw)
		if perr != nil {
			continue
		}
		for _, c := range certs {
			inter.AddCert(c)
		}
		if _, err = leaf.Verify(opts); err == nil {
			return nil
		}
	}
	return err
}

func (b *Broker) signingKey(ctx context.Context, certURL string) (*rsa.PublicKey, error) {
	b.hook.mu.Lock()
	key, ok := b.hook.certs[certURL]
	b.hook.mu.Unlock()
	if ok {
		return key, nil
	}
	raw, err := b.get(ctx, certURL, maxCertBody)
	if err != nil {
		return nil, fmt.Errorf("fetching signing certificate: %w", err)
	}
	if block, _ := pem.Decode(raw); block == nil {
		return nil, errors.New("signing certificate is not a PEM certificate")
	}
	certs, err := parseCerts(raw)
	if err != nil {
		return nil, fmt.Errorf("signing certificate: %w", err)
	}
	cert := certs[0]
	if now := time.Now(); now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, errors.New("signing certificate is not valid now")
	}
	if err := b.verifyChain(ctx, cert, certs[1:]); err != nil {
		return nil, fmt.Errorf("signing certificate is not trusted: %w", err)
	}
	key, ok = cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("signing certificate has no RSA key")
	}
	b.hook.mu.Lock()
	b.hook.certs[certURL] = key
	b.hook.mu.Unlock()
	return key, nil
}

func (b *Broker) confirm(ctx context.Context, subscribeURL string) error {
	if err := b.checkAWSURL(subscribeURL); err != nil {
		return fmt.Errorf("SubscribeURL: %w", err)
	}
	if u, _ := url.Parse(subscribeURL); (u.Path != "" && u.Path != "/") || u.Query().Get("Action") != "ConfirmSubscription" {
		return errors.New("SubscribeURL is not a ConfirmSubscription request")
	}
	if _, err := b.get(ctx, subscribeURL, maxCertBody); err != nil {
		return fmt.Errorf("ConfirmSubscription: %w", err)
	}
	return nil
}

// attrsSubjectPrefix starts the Subject Publish sets: the SHA-256 of the
// message attributes. SNS signs Subject but not MessageAttributes, so the
// webhook trusts the attributes only when they match a signed digest.
const attrsSubjectPrefix = "fletch-attrs:"

func attrsDigest(attrs map[string]string) string {
	raw, _ := json.Marshal(attrs)
	sum := sha256.Sum256(raw)
	return attrsSubjectPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

// decodeWebhook builds a message from a verified notification. Message
// attributes are unsigned, so anyone who can replay a signed notification
// could change them; they are used, envelope included, only when the
// signed Subject holds their digest, as this broker's Publish sets it.
// Otherwise the message has only signed fields: no Meta or Trace, the SNS
// MessageId and Timestamp, and the body as sent.
func (b *Broker) decodeWebhook(n *snsNotification) (*pubsub.RawMessage, error) {
	attrs := n.stringAttrs()
	if n.Subject != nil && len(n.MessageAttributes) == len(attrs) && subtle.ConstantTimeCompare([]byte(*n.Subject), []byte(attrsDigest(attrs))) == 1 {
		return b.decodeMessage(n.Message, attrs, n.MessageID, n.TopicArn, n.Timestamp)
	}
	return b.decodeMessage(n.Message, nil, n.MessageID, n.TopicArn, n.Timestamp)
}
