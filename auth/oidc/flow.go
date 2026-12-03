package oidc

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/auth"
)

type flowState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	ReturnTo string `json:"r"`
	Expires  int64  `json:"e"`
	// MaxAge is max_age in seconds when the login sent one, else nil.
	MaxAge *int64   `json:"m,omitempty"`
	ACR    []string `json:"a,omitempty"`
}

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (p *Provider) flowMAC(payload string) string {
	m := hmac.New(sha256.New, p.flowKey)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (p *Provider) flowCookie(value string, maxAge int) *http.Cookie {
	c := &http.Cookie{
		Name: p.cfg.flowCookie, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: p.cfg.secure, SameSite: http.SameSiteLaxMode,
	}
	if maxAge < 0 {
		c.Expires = time.Unix(0, 0)
	}
	return c
}

func (p *Provider) encodeFlow(f flowState) (string, error) {
	b, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	return payload + "." + p.flowMAC(payload), nil
}

func (p *Provider) decodeFlow(r *http.Request) (flowState, error) {
	ck, err := r.Cookie(p.cfg.flowCookie)
	if err != nil {
		return flowState{}, fmt.Errorf("%w: missing flow cookie", ErrFlow)
	}
	payload, mac, ok := strings.Cut(ck.Value, ".")
	if !ok || !hmac.Equal([]byte(mac), []byte(p.flowMAC(payload))) {
		return flowState{}, fmt.Errorf("%w: bad flow cookie signature", ErrFlow)
	}
	b, err := decodeSegment(payload)
	if err != nil {
		return flowState{}, fmt.Errorf("%w: flow cookie encoding", ErrFlow)
	}
	var f flowState
	if err := json.Unmarshal(b, &f); err != nil {
		return flowState{}, fmt.Errorf("%w: flow cookie payload", ErrFlow)
	}
	if !p.cfg.now().Before(time.Unix(f.Expires, 0)) {
		return flowState{}, fmt.Errorf("%w: flow expired", ErrFlow)
	}
	return f, nil
}

func safeLocalPath(s string) bool {
	if s == "" || s[0] != '/' || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\\r\n\t") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "" && u.Host == ""
}

// LoginHandler starts the authorization code flow: it stores state, nonce,
// and PKCE verifier in a signed short-lived cookie and redirects to the
// issuer. A local ?return_to= path is honored after sign-in.
func (p *Provider) LoginHandler() http.Handler { return p.loginHandler(p.cfg.stepUp) }

// StepUpHandler is LoginHandler for a step-up before a sensitive action: it
// sends prompt=login and max_age=maxAge (and acr_values when given), and the
// callback rejects an ID token whose auth_time is older than maxAge or whose
// acr is not one of acr. The new session's AuthTime and AMR come from the
// token.
func (p *Provider) StepUpHandler(maxAge time.Duration, acr ...string) http.Handler {
	su := stepUp{prompt: "login", maxAge: max(maxAge, 0), hasAge: true, acr: p.cfg.stepUp.acr}
	if len(acr) > 0 {
		su.acr = acr
	}
	return p.loginHandler(su)
}

func (p *Provider) loginHandler(su stepUp) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m, err := p.metadata(r.Context())
		if err != nil {
			p.fail(w, r, err)
			return
		}
		var f flowState
		for _, dst := range []*string{&f.State, &f.Nonce, &f.Verifier} {
			if *dst, err = randomToken(); err != nil {
				p.fail(w, r, err)
				return
			}
		}
		f.ReturnTo = "/"
		if rt := r.URL.Query().Get("return_to"); safeLocalPath(rt) {
			f.ReturnTo = rt
		}
		f.Expires = p.cfg.now().Add(p.cfg.flowTTL).Unix()
		if su.hasAge {
			secs := int64(su.maxAge / time.Second)
			f.MaxAge = &secs
		}
		f.ACR = su.acr
		val, err := p.encodeFlow(f)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		authURL, err := url.Parse(m.AuthorizationEndpoint)
		if err != nil {
			p.fail(w, r, fmt.Errorf("%w: %v", ErrProvider, err))
			return
		}
		q := authURL.Query()
		q.Set("response_type", "code")
		q.Set("client_id", p.cfg.clientID)
		q.Set("redirect_uri", p.cfg.redirectURL)
		q.Set("scope", strings.Join(p.cfg.scopes, " "))
		q.Set("state", f.State)
		q.Set("nonce", f.Nonce)
		q.Set("code_challenge", pkceChallenge(f.Verifier))
		q.Set("code_challenge_method", "S256")
		if su.prompt != "" {
			q.Set("prompt", su.prompt)
		}
		if f.MaxAge != nil {
			q.Set("max_age", strconv.FormatInt(*f.MaxAge, 10))
		}
		if len(su.acr) > 0 {
			q.Set("acr_values", strings.Join(su.acr, " "))
		}
		authURL.RawQuery = q.Encode()
		http.SetCookie(w, p.flowCookie(val, int(p.cfg.flowTTL/time.Second)))
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, authURL.String(), http.StatusFound)
	})
}

// CallbackHandler finishes the flow: it checks state, exchanges the code
// with the PKCE verifier, verifies the ID token, and creates a session.
func (p *Provider) CallbackHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		f, err := p.decodeFlow(r)
		http.SetCookie(w, p.flowCookie("", -1))
		if err != nil {
			p.fail(w, r, err)
			return
		}
		q := r.URL.Query()
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.State)) != 1 {
			p.fail(w, r, fmt.Errorf("%w: state mismatch", ErrFlow))
			return
		}
		if e := q.Get("error"); e != "" {
			p.fail(w, r, fmt.Errorf("%w: issuer returned error %q", ErrToken, e))
			return
		}
		code := q.Get("code")
		if code == "" {
			p.fail(w, r, fmt.Errorf("%w: missing code", ErrFlow))
			return
		}
		idToken, accessToken, err := p.exchange(r.Context(), code, f.Verifier)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		claims, err := p.verifyIDToken(r.Context(), idToken, f.Nonce, accessToken)
		if err == nil {
			err = p.checkStepUp(f, claims)
		}
		if err != nil {
			p.fail(w, r, err)
			return
		}
		u, err := p.cfg.mapper(r.Context(), claims)
		if err != nil {
			p.fail(w, r, err)
			return
		}
		if u.Subject == "" {
			p.fail(w, r, fmt.Errorf("%w: mapper returned an empty subject", auth.ErrForbidden))
			return
		}
		sess := auth.Session{Subject: u.Subject, Data: u.Data, AuthTime: claims.AuthTime, AMR: claims.AMR}
		if err := p.cookie.LoginSession(w, r, sess); err != nil {
			p.fail(w, r, err)
			return
		}
		http.Redirect(w, r, f.ReturnTo, http.StatusSeeOther)
	})
}

// checkStepUp enforces the max_age and acr_values the login sent.
func (p *Provider) checkStepUp(f flowState, c Claims) error {
	if f.MaxAge != nil {
		if c.AuthTime.IsZero() {
			return fmt.Errorf("%w: auth_time required with max_age", ErrToken)
		}
		limit := c.AuthTime.Add(time.Duration(*f.MaxAge)*time.Second + p.cfg.skew)
		if p.cfg.now().After(limit) {
			return fmt.Errorf("%w: auth_time older than max_age", ErrToken)
		}
	}
	if len(f.ACR) > 0 && !slices.Contains(f.ACR, c.ACR) {
		return fmt.Errorf("%w: acr %q not one of the requested acr_values", ErrToken, c.ACR)
	}
	return nil
}

// LogoutHandler deletes the session, clears the cookie, and redirects to the
// post-logout URL. It accepts only POST so a cross-site link cannot sign a
// user out; pair it with auth.OriginProtection.
func (p *Provider) LogoutHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := p.cookie.Logout(w, r); err != nil {
			p.fail(w, r, err)
			return
		}
		http.Redirect(w, r, p.cfg.postLogout, http.StatusSeeOther)
	})
}

func (p *Provider) exchange(ctx context.Context, code, verifier string) (idToken, accessToken string, err error) {
	m, err := p.metadata(ctx)
	if err != nil {
		return "", "", err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {p.cfg.redirectURL},
		"code_verifier": {verifier},
	}
	usePost := p.cfg.clientSecret != "" && len(m.TokenAuthMethods) > 0 &&
		!slices.Contains(m.TokenAuthMethods, "client_secret_basic") &&
		slices.Contains(m.TokenAuthMethods, "client_secret_post")
	if p.cfg.clientSecret == "" || usePost {
		form.Set("client_id", p.cfg.clientID)
	}
	if usePost {
		form.Set("client_secret", p.cfg.clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if p.cfg.clientSecret != "" && !usePost {
		req.SetBasicAuth(url.QueryEscape(p.cfg.clientID), url.QueryEscape(p.cfg.clientSecret))
	}
	res, err := p.cfg.client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("%w: token request: %v", ErrProvider, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return "", "", fmt.Errorf("%w: token response: %v", ErrProvider, err)
	}
	var tr struct {
		IDToken     string `json:"id_token"`
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	_ = json.Unmarshal(body, &tr)
	if res.StatusCode != http.StatusOK {
		if tr.Error != "" {
			return "", "", fmt.Errorf("%w: token endpoint rejected the code: %q", ErrToken, tr.Error)
		}
		return "", "", fmt.Errorf("%w: token endpoint status %d", ErrProvider, res.StatusCode)
	}
	if tr.IDToken == "" {
		return "", "", fmt.Errorf("%w: token response has no id_token", ErrToken)
	}
	return tr.IDToken, tr.AccessToken, nil
}

func (p *Provider) fail(w http.ResponseWriter, r *http.Request, err error) {
	if p.cfg.errorHandler != nil {
		p.cfg.errorHandler(w, r, err)
		return
	}
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrFlow):
		status = http.StatusBadRequest
	case errors.Is(err, ErrToken):
		status = http.StatusUnauthorized
	case errors.Is(err, auth.ErrForbidden):
		status = http.StatusForbidden
	case errors.Is(err, ErrProvider):
		status = http.StatusBadGateway
	}
	http.Error(w, http.StatusText(status), status)
}
