package sns

import (
	"context"
	"crypto"
	"crypto/rsa"
	_ "crypto/sha1"
	_ "crypto/sha256"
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
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxWebhookBody = 1 << 20
	maxCertBody    = 64 << 10
)

type webhookConfig struct {
	client      *http.Client
	domains     []string
	autoConfirm bool

	mu    sync.Mutex
	certs map[string]*rsa.PublicKey
}

func defaultWebhookConfig() webhookConfig {
	return webhookConfig{
		client:      &http.Client{Timeout: 10 * time.Second},
		domains:     []string{"amazonaws.com"},
		autoConfirm: true,
		certs:       map[string]*rsa.PublicKey{},
	}
}

// WithHTTPClient sets the client the webhook fetches signing certificates
// and confirms subscriptions with. Default: a client with a 10s timeout.
func WithHTTPClient(c *http.Client) Option {
	return func(b *Broker) {
		if c != nil {
			b.hook.client = c
		}
	}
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
		msg, err := b.decodeMessage(n.Message, n.stringAttrs(), n.MessageId, n.TopicArn, n.Timestamp)
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		msg.Topic = topic
		b.dispatch(msg)
	}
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
		"Message": n.Message, "MessageId": n.MessageId, "SubscribeURL": n.SubscribeURL,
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
	if err := b.checkAWSURL(n.SigningCertURL); err != nil {
		return fmt.Errorf("SigningCertURL: %w", err)
	}
	if u, _ := url.Parse(n.SigningCertURL); !strings.HasSuffix(u.Path, ".pem") {
		return errors.New("SigningCertURL: not a .pem file")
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
	host := strings.ToLower(u.Hostname())
	for _, d := range b.hook.domains {
		re := `^sns\.[a-z0-9-]+\.` + regexp.QuoteMeta(strings.ToLower(d)) + `$`
		if ok, _ := regexp.MatchString(re, host); ok {
			return nil
		}
	}
	return fmt.Errorf("host %q is not an SNS endpoint", host)
}

func (b *Broker) signingKey(ctx context.Context, certURL string) (*rsa.PublicKey, error) {
	b.hook.mu.Lock()
	key, ok := b.hook.certs[certURL]
	b.hook.mu.Unlock()
	if ok {
		return key, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, certURL, nil)
	if err != nil {
		return nil, err
	}
	res, err := b.hook.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching signing certificate: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching signing certificate: %s", res.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxCertBody))
	if err != nil {
		return nil, fmt.Errorf("fetching signing certificate: %w", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("signing certificate is not a PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("signing certificate: %w", err)
	}
	if now := time.Now(); now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, errors.New("signing certificate is not valid now")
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
	if u, _ := url.Parse(subscribeURL); u.Query().Get("Action") != "ConfirmSubscription" {
		return errors.New("SubscribeURL is not a ConfirmSubscription request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, subscribeURL, nil)
	if err != nil {
		return err
	}
	res, err := b.hook.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxCertBody))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("ConfirmSubscription: %s", res.Status)
	}
	return nil
}
