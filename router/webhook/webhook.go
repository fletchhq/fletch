// Package webhook receives signed webhook deliveries: it reads the raw body
// with a size cap, verifies the signature over those exact bytes, drops
// events it has already processed, and decodes the JSON payload. It depends
// only on the standard library.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultMaxBody is the body size cap when none is set.
const DefaultMaxBody = 1 << 20

var (
	// ErrBodyTooLarge is returned by ReadBody for a body over the cap.
	ErrBodyTooLarge = errors.New("webhook: body too large")
	// ErrMissingSignature means the signature (or timestamp) header is absent.
	ErrMissingSignature = errors.New("webhook: missing signature")
	// ErrBadSignature means no signature matched the body.
	ErrBadSignature = errors.New("webhook: signature mismatch")
	// ErrStaleTimestamp means the timestamp is outside the replay window.
	ErrStaleTimestamp = errors.New("webhook: timestamp outside tolerance")
)

// ReadBody reads the whole request body, failing with ErrBodyTooLarge past
// max bytes. A max of zero or less uses DefaultMaxBody. Verify the signature
// against these bytes before decoding them.
func ReadBody(w http.ResponseWriter, r *http.Request, max int64) ([]byte, error) {
	if max <= 0 {
		max = DefaultMaxBody
	}
	if r.ContentLength > max {
		return nil, ErrBodyTooLarge
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, ErrBodyTooLarge
		}
		return nil, err
	}
	return b, nil
}

// Verifier checks that a delivery is authentic. body is the raw request body.
type Verifier interface {
	Verify(r *http.Request, body []byte) error
}

// VerifierFunc adapts a function to a Verifier.
type VerifierFunc func(r *http.Request, body []byte) error

// Verify calls f.
func (f VerifierFunc) Verify(r *http.Request, body []byte) error { return f(r, body) }

// Encoding is how an HMAC signature is written in its header.
type Encoding int

const (
	// Hex is lowercase hexadecimal. The default.
	Hex Encoding = iota
	// Base64 is standard base64.
	Base64
)

// HMACVerifier verifies an HMAC-SHA256 signature header, with an optional
// signed timestamp to block replays.
type HMACVerifier struct {
	// Secrets are the accepted signing secrets. More than one allows rotation.
	Secrets [][]byte
	// SignatureHeader holds the signature, or several separated by commas or
	// spaces. Required.
	SignatureHeader string
	// Prefix is stripped from each signature before comparing, such as
	// "sha256=" or "v1=".
	Prefix string
	// Encoding of the signature. Default Hex.
	Encoding Encoding
	// TimestampHeader, when set, must carry Unix seconds. The signed payload
	// becomes "<timestamp>.<body>" and the timestamp must be within Tolerance.
	TimestampHeader string
	// Tolerance is the replay window. Default 5 minutes.
	Tolerance time.Duration
	// Now overrides the clock for tests.
	Now func() time.Time
}

// NewHMACVerifier returns a verifier for one secret reading signatureHeader.
func NewHMACVerifier(secret, signatureHeader string) *HMACVerifier {
	return &HMACVerifier{Secrets: [][]byte{[]byte(secret)}, SignatureHeader: signatureHeader}
}

// Sign returns the signature of body, for tests and for sending webhooks.
// ts is included in the signed payload when TimestampHeader is set.
func (v *HMACVerifier) Sign(secret []byte, ts string, body []byte) string {
	sig := v.mac(secret, ts, body)
	if v.Encoding == Base64 {
		return v.Prefix + base64.StdEncoding.EncodeToString(sig)
	}
	return v.Prefix + hex.EncodeToString(sig)
}

func (v *HMACVerifier) mac(secret []byte, ts string, body []byte) []byte {
	m := hmac.New(sha256.New, secret)
	if v.TimestampHeader != "" {
		m.Write([]byte(ts))
		m.Write([]byte("."))
	}
	m.Write(body)
	return m.Sum(nil)
}

// Verify implements Verifier. Comparison is constant time.
func (v *HMACVerifier) Verify(r *http.Request, body []byte) error {
	raw := strings.Join(r.Header.Values(v.SignatureHeader), ",")
	if strings.TrimSpace(raw) == "" || len(v.Secrets) == 0 {
		return ErrMissingSignature
	}
	ts := ""
	if v.TimestampHeader != "" {
		ts = strings.TrimSpace(r.Header.Get(v.TimestampHeader))
		if ts == "" {
			return ErrMissingSignature
		}
		sec, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			return ErrStaleTimestamp
		}
		now := time.Now
		if v.Now != nil {
			now = v.Now
		}
		tol := v.Tolerance
		if tol <= 0 {
			tol = 5 * time.Minute
		}
		if d := now().Sub(time.Unix(sec, 0)); d > tol || d < -tol {
			return ErrStaleTimestamp
		}
	}
	var candidates [][]byte
	for _, tok := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' }) {
		tok = strings.TrimPrefix(tok, v.Prefix)
		var b []byte
		var err error
		if v.Encoding == Base64 {
			b, err = base64.StdEncoding.DecodeString(tok)
		} else {
			b, err = hex.DecodeString(tok)
		}
		if err == nil {
			candidates = append(candidates, b)
		}
	}
	ok := false
	for _, secret := range v.Secrets {
		want := v.mac(secret, ts, body)
		for _, got := range candidates {
			if hmac.Equal(got, want) {
				ok = true
			}
		}
	}
	if !ok {
		return ErrBadSignature
	}
	return nil
}

// SignedEventIDer is implemented by a Verifier that can name a delivery
// from the bytes its signature covers. Handle's default event ID uses it,
// so de-duplication never trusts a header the signature leaves out.
type SignedEventIDer interface {
	SignedEventID(r *http.Request, body []byte) string
}

// SignedEventID implements SignedEventIDer. The signature covers only the
// timestamp and body, never an ID header, so the ID is the body's
// top-level string "id", else a SHA-256 of the signed payload.
func (v *HMACVerifier) SignedEventID(r *http.Request, body []byte) string {
	if id := bodyID(body); id != "" {
		return id
	}
	h := sha256.New()
	if v.TimestampHeader != "" {
		h.Write([]byte(strings.TrimSpace(r.Header.Get(v.TimestampHeader))))
		h.Write([]byte("."))
	}
	h.Write(body)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Store remembers which event IDs were processed.
type Store interface {
	// Claim records id and reports whether this is the first claim. A claim
	// expires after ttl.
	Claim(ctx context.Context, id string, ttl time.Duration) (bool, error)
	// Release forgets id so a retry is processed again. Handle calls it when
	// the handler fails.
	Release(ctx context.Context, id string) error
}

// MemoryStore is a Store for one process.
type MemoryStore struct {
	mu   sync.Mutex
	seen map[string]time.Time
	now  func() time.Time
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{seen: map[string]time.Time{}, now: time.Now}
}

// Claim implements Store.
func (s *MemoryStore) Claim(_ context.Context, id string, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if exp, ok := s.seen[id]; ok && now.Before(exp) {
		return false, nil
	}
	if len(s.seen) >= 4096 {
		for k, exp := range s.seen {
			if !now.Before(exp) {
				delete(s.seen, k)
			}
		}
	}
	s.seen[id] = now.Add(ttl)
	return true, nil
}

// Release implements Store.
func (s *MemoryStore) Release(_ context.Context, id string) error {
	s.mu.Lock()
	delete(s.seen, id)
	s.mu.Unlock()
	return nil
}

// Option configures Handle.
type Option func(*config)

type config struct {
	maxBody int64
	ttl     time.Duration
	eventID func(r *http.Request, body []byte) string
}

// MaxBody sets the body size cap. Default DefaultMaxBody.
func MaxBody(n int64) Option { return func(c *config) { c.maxBody = n } }

// DedupeTTL sets how long an event ID is remembered. Default 24 hours.
func DedupeTTL(d time.Duration) Option { return func(c *config) { c.ttl = d } }

// EventID sets how the event ID is found. Return "" for none, which skips
// de-duplication for that delivery. The default asks a Verifier that
// implements SignedEventIDer, such as HMACVerifier; for any other Verifier
// it reads the Webhook-Id, X-Webhook-Id or X-Event-Id header, then a
// top-level string "id" in the JSON.
func EventID(f func(r *http.Request, body []byte) string) Option {
	return func(c *config) { c.eventID = f }
}

func defaultEventID(r *http.Request, body []byte) string {
	for _, h := range []string{"Webhook-Id", "X-Webhook-Id", "X-Event-Id"} {
		if v := r.Header.Get(h); v != "" {
			return v
		}
	}
	return bodyID(body)
}

func bodyID(body []byte) string {
	var probe struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(body, &probe) == nil {
		return probe.ID
	}
	return ""
}

// Handle returns a handler for POST deliveries. For each one it reads the
// raw body (413 past the cap), verifies the signature (401), drops an event
// already seen in store (200, handler not called), decodes the JSON into T
// (400), and calls fn. If fn fails the event is released for the sender's
// retry and the answer is 500. A nil store turns de-duplication off.
func Handle[T any](v Verifier, store Store, fn func(ctx context.Context, event T) error, opts ...Option) http.Handler {
	cfg := config{maxBody: DefaultMaxBody, ttl: 24 * time.Hour, eventID: defaultEventID}
	if s, ok := v.(SignedEventIDer); ok {
		cfg.eventID = s.SignedEventID
	}
	for _, o := range opts {
		o(&cfg)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		body, err := ReadBody(w, r, cfg.maxBody)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, ErrBodyTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, http.StatusText(status), status)
			return
		}
		if err := v.Verify(r, body); err != nil {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		var event T
		if err := json.Unmarshal(body, &event); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		id := ""
		if store != nil {
			if id = cfg.eventID(r, body); id != "" {
				first, err := store.Claim(r.Context(), id, cfg.ttl)
				if err != nil {
					http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
					return
				}
				if !first {
					w.WriteHeader(http.StatusOK)
					return
				}
			}
		}
		if err := fn(r.Context(), event); err != nil {
			if id != "" {
				_ = store.Release(context.WithoutCancel(r.Context()), id)
			}
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}
