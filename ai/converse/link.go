package converse

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// LinkStore keeps the links of a Bot: platform threads to agent threads,
// and platform users to app users. ainock.Links stores them in SQL.
// Implementations must be safe for concurrent use.
type LinkStore interface {
	// Thread returns the agent thread linked to a platform thread, or "".
	Thread(ctx context.Context, platform, channel, thread string) (string, error)
	// LinkThread links a platform thread to threadID unless it is linked
	// already, and returns the thread it is linked to.
	LinkThread(ctx context.Context, platform, channel, thread, threadID string) (string, error)
	// User returns the app user linked to a platform user, or "".
	User(ctx context.Context, platform, platformUser string) (string, error)
	// LinkUser links a platform user to userID, replacing any earlier link.
	LinkUser(ctx context.Context, platform, platformUser, userID string) error
}

// MemoryLinks returns a LinkStore in memory, for tests and development.
func MemoryLinks() LinkStore {
	return &memoryLinks{threads: map[string]string{}, users: map[string]string{}}
}

type memoryLinks struct {
	mu      sync.Mutex
	threads map[string]string
	users   map[string]string
}

func key(parts ...string) string {
	k := ""
	for _, p := range parts {
		k += strconv.Itoa(len(p)) + ":" + p
	}
	return k
}

func (m *memoryLinks) Thread(_ context.Context, platform, channel, thread string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.threads[key(platform, channel, thread)], nil
}

func (m *memoryLinks) LinkThread(_ context.Context, platform, channel, thread, threadID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := key(platform, channel, thread)
	if id, ok := m.threads[k]; ok {
		return id, nil
	}
	m.threads[k] = threadID
	return threadID, nil
}

func (m *memoryLinks) User(_ context.Context, platform, platformUser string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.users[key(platform, platformUser)], nil
}

func (m *memoryLinks) LinkUser(_ context.Context, platform, platformUser, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.users[key(platform, platformUser)] = userID
	return nil
}

// DefaultLinkTTL is how long a link URL stays valid.
const DefaultLinkTTL = 15 * time.Minute

// Errors of Linker.Verify.
var (
	ErrLinkInvalid = errors.New("converse: link signature is invalid")
	ErrLinkExpired = errors.New("converse: link has expired")
)

// Linker issues and checks signed URLs that link a platform user to an app
// user. With Link(linker) a Bot answers unlinked senders with such a URL
// and refuses their messages.
type Linker struct {
	secret []byte
	base   string
	ttl    time.Duration
	now    func() time.Time
}

// LinkerOption configures a Linker.
type LinkerOption func(*Linker)

// LinkTTL sets how long a URL stays valid. Default DefaultLinkTTL.
func LinkTTL(d time.Duration) LinkerOption { return func(l *Linker) { l.ttl = d } }

// LinkClock overrides the clock, for tests.
func LinkClock(now func() time.Time) LinkerOption { return func(l *Linker) { l.now = now } }

// NewLinker signs with secret, which must be at least 32 bytes, URLs that
// point at baseURL, where the app serves Linker.Handler behind its login.
func NewLinker(secret []byte, baseURL string, opts ...LinkerOption) (*Linker, error) {
	if len(secret) < 32 {
		return nil, errors.New("converse: NewLinker needs a secret of at least 32 bytes")
	}
	if _, err := url.Parse(baseURL); err != nil || baseURL == "" {
		return nil, errors.New("converse: NewLinker needs a base URL")
	}
	l := &Linker{secret: append([]byte(nil), secret...), base: baseURL, ttl: DefaultLinkTTL, now: time.Now}
	for _, o := range opts {
		o(l)
	}
	return l, nil
}

func (l *Linker) sign(platform, user, exp string) string {
	m := hmac.New(sha256.New, l.secret)
	m.Write([]byte(key("converse-link", platform, user, exp)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// URL returns a link URL for the platform user, valid for the TTL.
func (l *Linker) URL(platform, platformUser string) string {
	exp := strconv.FormatInt(l.now().Add(l.ttl).Unix(), 10)
	u, _ := url.Parse(l.base)
	q := u.Query()
	q.Set("platform", platform)
	q.Set("user", platformUser)
	q.Set("exp", exp)
	q.Set("sig", l.sign(platform, platformUser, exp))
	u.RawQuery = q.Encode()
	return u.String()
}

// Verify checks the signature and expiry of a link URL's query, in
// constant time, and returns the platform user it names.
func (l *Linker) Verify(q url.Values) (platform, platformUser string, err error) {
	platform, platformUser, exp, sig := q.Get("platform"), q.Get("user"), q.Get("exp"), q.Get("sig")
	if platform == "" || platformUser == "" || !hmac.Equal([]byte(sig), []byte(l.sign(platform, platformUser, exp))) {
		return "", "", ErrLinkInvalid
	}
	sec, err := strconv.ParseInt(exp, 10, 64)
	if err != nil {
		return "", "", ErrLinkInvalid
	}
	if !l.now().Before(time.Unix(sec, 0)) {
		return "", "", ErrLinkExpired
	}
	return platform, platformUser, nil
}

var confirmPage = template.Must(template.New("link").Parse(`<!doctype html>
<meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Link your account</title>
<form method="post">
<p>Link the {{.Platform}} user <strong>{{.User}}</strong> to your account? Messages from that user will act as you.</p>
{{range $k, $v := .Query}}<input type="hidden" name="{{$k}}" value="{{index $v 0}}">{{end}}
<button type="submit">Link account</button>
</form>
`))

// Handler serves link URLs: GET shows a confirmation form and POST links
// the platform user to the app user that appUser reads from the request,
// such as the session's user. Mount it behind the app's login; a request
// with no app user gets 401. A POST must come from the same site.
func (l *Linker) Handler(store LinkStore, appUser func(r *http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		user := appUser(r)
		if user == "" {
			http.Error(w, "sign in to link your account", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet:
			platform, pu, err := l.Verify(r.URL.Query())
			if err != nil {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_ = confirmPage.Execute(w, map[string]any{"Platform": platform, "User": pu, "Query": r.URL.Query()})
		case http.MethodPost:
			if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
				http.Error(w, "cross-site request", http.StatusForbidden)
				return
			}
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			platform, pu, err := l.Verify(r.PostForm)
			if err != nil {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			if err := store.LinkUser(r.Context(), platform, pu, user); err != nil {
				http.Error(w, "could not link the account", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("Linked. You can go back to the chat."))
		default:
			w.Header().Set("Allow", "GET, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}
