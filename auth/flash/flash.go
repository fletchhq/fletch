// Package flash carries one-time messages across a redirect in an
// HMAC-SHA256 signed, short-lived cookie. It uses only the standard library.
//
//	f, _ := flash.New(secret)
//	f.Set(w, "success", "Profile saved")
//	http.Redirect(w, r, "/profile", http.StatusSeeOther)
//	...
//	msgs, _ := f.Pop(w, r) // on the next request; the cookie is cleared
package flash

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// MinSecretLen is the shortest accepted HMAC secret.
const MinSecretLen = 32

// maxValueLen keeps the cookie under the 4096-byte limit browsers enforce.
const maxValueLen = 3800

// ErrTooLarge is returned by Set when the messages do not fit in a cookie.
var ErrTooLarge = errors.New("flash: messages too large for a cookie")

// Message is one flash message. Kind is the app's own label, such as
// "success" or "error".
type Message struct {
	Kind string `json:"k"`
	Text string `json:"t"`
}

// Option configures a Flash.
type Option func(*Flash)

// WithClock sets the clock used for expiry, for deterministic tests.
func WithClock(now func() time.Time) Option {
	return func(f *Flash) {
		if now != nil {
			f.now = now
		}
	}
}

// WithMaxAge sets how long a message stays valid. The default is 5 minutes.
func WithMaxAge(d time.Duration) Option { return func(f *Flash) { f.maxAge = d } }

// WithCookieName sets the cookie name. The default is "fletch_flash".
func WithCookieName(name string) Option { return func(f *Flash) { f.name = name } }

// WithPath sets the cookie path. The default is "/".
func WithPath(p string) Option { return func(f *Flash) { f.path = p } }

// WithSecure sets the Secure attribute. It defaults to true; turn it off only
// for plain-HTTP local development.
func WithSecure(secure bool) Option { return func(f *Flash) { f.secure = secure } }

// Flash sets and reads flash messages.
type Flash struct {
	secret []byte
	name   string
	path   string
	secure bool
	maxAge time.Duration
	now    func() time.Time
}

// New returns a Flash that signs with secret, which must be at least
// MinSecretLen bytes.
func New(secret []byte, opts ...Option) (*Flash, error) {
	if len(secret) < MinSecretLen {
		return nil, errors.New("flash: secret must be at least 32 bytes")
	}
	f := &Flash{
		secret: append([]byte(nil), secret...), name: "fletch_flash", path: "/",
		secure: true, maxAge: 5 * time.Minute, now: time.Now,
	}
	for _, o := range opts {
		o(f)
	}
	return f, nil
}

type payload struct {
	Exp  int64     `json:"e"`
	Msgs []Message `json:"m"`
}

func (f *Flash) sign(body string) string {
	mac := hmac.New(sha256.New, f.secret)
	mac.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Set stores one message for the next request, replacing any message set
// earlier in the same response. Use SetMessages for several.
func (f *Flash) Set(w http.ResponseWriter, kind, text string) error {
	return f.SetMessages(w, Message{Kind: kind, Text: text})
}

// SetMessages stores msgs for the next request.
func (f *Flash) SetMessages(w http.ResponseWriter, msgs ...Message) error {
	exp := f.now().Add(f.maxAge)
	raw, err := json.Marshal(payload{Exp: exp.Unix(), Msgs: msgs})
	if err != nil {
		return err
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	value := body + "." + f.sign(body)
	if len(value) > maxValueLen {
		return ErrTooLarge
	}
	http.SetCookie(w, f.cookie(value, exp, int(f.maxAge/time.Second)))
	return nil
}

func (f *Flash) cookie(value string, exp time.Time, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: f.name, Value: value, Path: f.path, Expires: exp, MaxAge: maxAge,
		HttpOnly: true, Secure: f.secure, SameSite: http.SameSiteLaxMode,
	}
}

// Pop returns the messages the request carries and clears the cookie. A
// missing, forged, or expired cookie gives no messages; a bad cookie is
// cleared too.
func (f *Flash) Pop(w http.ResponseWriter, r *http.Request) ([]Message, bool) {
	ck, err := r.Cookie(f.name)
	if err != nil {
		return nil, false
	}
	http.SetCookie(w, f.cookie("", time.Unix(0, 0), -1))
	i := strings.LastIndexByte(ck.Value, '.')
	if i <= 0 {
		return nil, false
	}
	body, sig := ck.Value[:i], ck.Value[i+1:]
	if subtle.ConstantTimeCompare([]byte(sig), []byte(f.sign(body))) != 1 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, false
	}
	var p payload
	if json.Unmarshal(raw, &p) != nil || !f.now().Before(time.Unix(p.Exp, 0)) || len(p.Msgs) == 0 {
		return nil, false
	}
	return p.Msgs, true
}
