package app_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/oidc"
	authredis "github.com/fletchhq/fletch/auth/redis"
	cacheredis "github.com/fletchhq/fletch/cache/redis"
	"github.com/fletchhq/fletch/examples/taskflow/app"
	"github.com/fletchhq/fletch/examples/taskflow/app/presets"
	"github.com/fletchhq/fletch/examples/taskflow/public"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/mail/postmark"
	"github.com/fletchhq/fletch/storage/s3"
	"github.com/fletchhq/fletch/testkit"
)

const (
	cdnOrigin        = "https://cdn.example.com"
	appOrigin        = "http://127.0.0.1:8080"
	oidcClientID     = "taskflow"
	oidcClientSecret = "oidc-client-secret-do-not-leak"
	s3AccessKey      = "AKIATASKFLOW"
	s3SecretKey      = "s3-secret-key-do-not-leak"
	postmarkToken    = "postmark-token-do-not-leak"
	redisPassword    = "redis-password-do-not-leak"
	imgproxyKey      = "imgproxy-key-do-not-leak"
	imgproxySalt     = "imgproxy-salt-do-not-leak"
)

// profile is one configuration of TaskFlow's services. Every behavioral
// test runs once per profile against the same handlers and templates.
type profile struct {
	name string
	// assetOrigin prefixes asset URLs in the markup: empty when the app
	// serves them itself, the CDN otherwise.
	assetOrigin string
	// auth is the reported Authenticator and authSecret its redacted key.
	auth, authSecret string
	providers        map[string]string
	// secrets must never appear in the inspect output.
	secrets []string
	swap    func(t *testing.T, tk *kit, d *app.Deps)
}

var (
	defaultProfile = profile{
		name: "default", auth: "taskflow.policy", authSecret: "secret",
		providers: map[string]string{"assets": "assets.default", "images": "images.local"},
	}
	swappedProfile = profile{
		name: "swapped", assetOrigin: cdnOrigin, auth: "auth.oidc", authSecret: "signing_key",
		providers: map[string]string{
			"assets": "importmap", "images": "images.imgproxy", "storage": "storage.s3",
			"cache": "cache.redis", "sessions": "auth.redis", "mailer": "mail.postmark",
		},
		secrets: []string{
			oidcClientSecret, s3SecretKey, postmarkToken, redisPassword, imgproxyKey, imgproxySalt,
			hex.EncodeToString([]byte(imgproxyKey)), hex.EncodeToString([]byte(imgproxySalt)),
		},
		swap: swapEverything,
	}
)

func eachProfile(t *testing.T, test func(*testing.T, profile)) {
	for _, p := range []profile{defaultProfile, swappedProfile} {
		t.Run(p.name, func(t *testing.T) { test(t, p) })
	}
}

// swapEverything replaces every service with its 1% provider, each backed
// by an in-process server: S3, Postmark, an OIDC issuer, and Redis.
func swapEverything(t *testing.T, tk *kit, d *app.Deps) {
	t.Helper()
	bucket := newFakeS3(t)
	store := newS3Store(bucket.URL, bucket.Client())

	mr := miniredis.RunT(t)
	mr.RequireAuth(redisPassword)
	cache := cacheredis.New(cacheredis.Addr(mr.Addr()), cacheredis.Password(redisPassword), cacheredis.Prefix("taskflow:cache:"))
	sessions := authredis.New(authredis.Addr(mr.Addr()), authredis.Password(redisPassword), authredis.Clock(tk.Clock.Now))
	t.Cleanup(func() {
		cache.Close()
		sessions.Close()
	})

	outbox := newFakePostmark(t, tk.Mail)
	idp := newFakeIdP(t, tk.Clock.Now)
	signIn, err := newOIDC(idp.URL, idp.Client(), sessions, tk.Clock.Now, tk.DB.DB)
	if err != nil {
		t.Fatal(err)
	}

	tk.Storage, tk.Cache, tk.Sessions = store, cache, sessions
	d.Storage, d.Cache, d.Sessions = store, cache, sessions
	d.Mailer = newPostmark(outbox.URL, outbox.Client())
	d.Assets = assets.ImportMap(public.Dist(), assets.WithCDN(cdnOrigin))
	d.Images = images.Imgproxy("https://img.example.com", []byte(imgproxyKey), []byte(imgproxySalt), images.WithPresets(presets.All...))
	d.SignIn = signIn
	tk.signIn = func(t *testing.T, user int64) string {
		t.Helper()
		return idp.signIn(t, tk, emailOf(t, tk, user))
	}
}

func newS3Store(endpoint string, client *http.Client) *s3.Store {
	return s3.New(s3.Endpoint(endpoint), s3.Bucket("taskflow"), s3.Region("us-east-1"),
		s3.Credentials(s3AccessKey, s3SecretKey), s3.HTTPClient(client))
}

func newPostmark(endpoint string, client *http.Client) *postmark.Mailer {
	return postmark.New(postmark.Endpoint(endpoint), postmark.Token(postmarkToken), postmark.HTTPClient(client))
}

// newOIDC signs TaskFlow users in by the verified email of the ID token.
func newOIDC(issuer string, client *http.Client, sessions auth.SessionStore, now func() time.Time, db *sql.DB) (*oidc.Provider, error) {
	return oidc.New(
		oidc.Issuer(issuer), oidc.ClientID(oidcClientID), oidc.ClientSecret(oidcClientSecret),
		oidc.RedirectURL(appOrigin+"/auth/callback"), oidc.Scopes("email"),
		oidc.Secret([]byte(secret)), oidc.Sessions(sessions), oidc.Secure(false),
		oidc.Clock(now), oidc.HTTPClient(client),
		oidc.UserMapper(func(ctx context.Context, c oidc.Claims) (oidc.User, error) {
			if !c.EmailVerified {
				return oidc.User{}, auth.ErrForbidden
			}
			var id int64
			if err := db.QueryRowContext(ctx, `SELECT id FROM users WHERE email = ?`, c.Email).Scan(&id); err != nil {
				return oidc.User{}, fmt.Errorf("%w: %s", auth.ErrForbidden, c.Email)
			}
			return oidc.User{Subject: strconv.FormatInt(id, 10)}, nil
		}),
	)
}

func emailOf(t *testing.T, tk *kit, user int64) string {
	t.Helper()
	var email string
	if err := tk.DB.QueryRow(`SELECT email FROM users WHERE id = ?`, user).Scan(&email); err != nil {
		t.Fatal(err)
	}
	return email
}

// TestSwapByteIdenticalAndInspect: the handlers and templates name no swap
// provider, both configurations build without touching the network, and
// inspect reports each provider with its secrets redacted.
func TestSwapByteIdenticalAndInspect(t *testing.T) {
	swapImports := []string{
		"/storage/s3", "/mail/postmark", "/mail/resend", "/auth/oidc", "/auth/redis",
		"/cache/redis", "/images/prewarm", "/images/vips", "miniredis", "go-redis",
	}
	files, err := filepath.Glob(filepath.Join("api", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	pages, _ := filepath.Glob(filepath.Join("pages", "*.go"))
	files = append(append(files, pages...), "routes.go")
	if len(files) < 4 {
		t.Fatalf("found only %v", files)
	}
	for _, f := range files {
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			for _, bad := range swapImports {
				if strings.Contains(path, bad) {
					t.Errorf("%s imports the swap provider %s", f, path)
				}
			}
		}
	}

	var dialed atomic.Int32
	offline := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dialed.Add(1)
		return nil, errors.New("no network in constructors")
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().String()
	ln.Close()

	base := testkit.New(t, testkit.WithTemplate(template))
	deps := func() app.Deps {
		return app.Deps{
			DB: base.DB.DB, Sessions: base.Sessions, Queue: base.Quiver, PubSub: base.PubSub, Mailer: base.Mail,
			Storage: base.Storage, Cache: base.Cache, Now: base.Clock.Now, Secret: []byte(secret),
		}
	}
	def, err := app.New(deps())
	if err != nil {
		t.Fatal(err)
	}

	sessions := authredis.New(authredis.URL("redis://:"+redisPassword+"@"+closed+"/0"), authredis.Clock(base.Clock.Now))
	cache := cacheredis.New(cacheredis.URL("redis://:" + redisPassword + "@" + closed + "/1"))
	t.Cleanup(func() {
		cache.Close()
		sessions.Close()
	})
	signIn, err := newOIDC("http://"+closed, offline, sessions, base.Clock.Now, base.DB.DB)
	if err != nil {
		t.Fatal(err)
	}
	d := deps()
	d.Sessions, d.Cache = sessions, cache
	d.Storage = newS3Store("http://"+closed, offline)
	d.Mailer = newPostmark("http://"+closed+"/email", offline)
	d.Assets = assets.ImportMap(public.Dist(), assets.WithCDN(cdnOrigin))
	d.Images = images.Imgproxy("http://"+closed, []byte(imgproxyKey), []byte(imgproxySalt), images.WithPresets(presets.All...))
	d.SignIn = signIn
	swapped, err := app.New(d)
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		app *fletch.App
		p   profile
	}{{def, defaultProfile}, {swapped, swappedProfile}} {
		var out bytes.Buffer
		if !c.app.HandleInspectFlag([]string{"--fletch-inspect"}, &out) {
			t.Fatalf("%s: --fletch-inspect was not handled", c.p.name)
		}
		var rep struct {
			Subsystems map[string]struct {
				Provider string            `json:"provider"`
				Settings map[string]string `json:"settings"`
			} `json:"subsystems"`
			Assets struct {
				CDN string `json:"cdn"`
			} `json:"assets"`
		}
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("%s: inspect output is not JSON: %v\n%s", c.p.name, err, out.String())
		}
		for name, want := range c.p.providers {
			if got := rep.Subsystems[name].Provider; got != want {
				t.Errorf("%s: %s provider %q, want %q", c.p.name, name, got, want)
			}
		}
		if got := rep.Subsystems["auth"]; got.Provider != c.p.auth || got.Settings[c.p.authSecret] != auth.Redacted {
			t.Errorf("%s: auth = %+v, want %s with %s redacted", c.p.name, got, c.p.auth, c.p.authSecret)
		}
		if rep.Assets.CDN != c.p.assetOrigin {
			t.Errorf("%s: assets cdn %q, want %q", c.p.name, rep.Assets.CDN, c.p.assetOrigin)
		}
		for _, leak := range append([]string{secret}, c.p.secrets...) {
			if bytes.Contains(out.Bytes(), []byte(leak)) {
				t.Errorf("%s: the inspect output contains %q", c.p.name, leak)
			}
		}
		t.Logf("%s inspect:\n%s", c.p.name, out.String())
	}
	if n := dialed.Load(); n != 0 {
		t.Errorf("building and inspecting the swapped app made %d HTTP requests", n)
	}

	defRoutes := map[string]bool{}
	for _, r := range def.Registry().Routes() {
		defRoutes[r.Method+" "+r.Pattern] = true
	}
	swapRoutes := map[string]bool{}
	for _, r := range swapped.Registry().Routes() {
		swapRoutes[r.Method+" "+r.Pattern] = true
	}
	for r := range defRoutes {
		if !swapRoutes[r] {
			t.Errorf("route %q is missing from the swapped app", r)
		}
	}
	var extra []string
	for r := range swapRoutes {
		if !defRoutes[r] {
			extra = append(extra, r)
		}
	}
	sort.Strings(extra)
	if want := []string{"GET /auth/callback", "GET /auth/login", "POST /auth/logout"}; !slices.Equal(extra, want) {
		t.Errorf("the swapped app adds routes %v, want only the sign-in flow %v", extra, want)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestUploadPrewarmsVariants: an upload to S3 through the app's store
// queues a prewarm job by itself, and running due jobs makes every variant
// of the preset before any visitor asks for one.
func TestUploadPrewarmsVariants(t *testing.T) {
	bucket := newFakeS3(t)
	store := newS3Store(bucket.URL, bucket.Client())
	variants := &countingVariants{VariantStore: images.MemoryVariants()}
	tk := newKit(t, profile{name: "prewarm", swap: func(t *testing.T, tk *kit, d *app.Deps) {
		tk.Storage, d.Storage = store, store
		d.PrewarmPresets = map[string][]string{"avatars/": {"avatar"}}
		d.Images = images.New(images.WithPresets(presets.All...), images.WithVariants(variants),
			images.WithSource(images.KindStored, images.StorageSource(store)),
			images.WithAuthorizer(images.AuthorizerFunc(func(context.Context, images.Ref) error { return nil })))
	}})
	ctx := context.Background()

	if err := tk.App.Storage().Put(ctx, "notes/readme.txt", strings.NewReader("not an image")); err != nil {
		t.Fatal(err)
	}
	if n := tk.Jobs.RunDue(ctx); n != 0 {
		t.Fatalf("an upload outside every prewarm prefix queued %d jobs", n)
	}

	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 96, 96))
	for i := range img.Pix {
		img.Pix[i] = uint8(i)
	}
	img.Set(0, 0, color.White)
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := tk.App.Storage().Put(ctx, "avatars/ada.png", &buf); err != nil {
		t.Fatal(err)
	}
	if n := variants.puts.Load(); n != 0 {
		t.Fatalf("%d variants before the job ran", n)
	}
	if n := tk.Jobs.RunDue(ctx); n != 1 {
		t.Fatalf("RunDue ran %d jobs, want the one prewarm the upload queued", n)
	}
	if n := variants.puts.Load(); n < 2 {
		t.Errorf("the prewarm stored %d variants, want both avatar widths", n)
	}
	if n := bucket.gets("avatars/ada.png"); n < 1 {
		t.Errorf("the prewarm read the upload from S3 %d times", n)
	}

	pic, err := tk.App.Images().Picture(ctx, images.Stored("avatars/ada.png"), "avatar")
	if err != nil {
		t.Fatal(err)
	}
	puts := variants.puts.Load()
	res := tk.Get(pic.Src).RequireStatus(http.StatusOK)
	if ct := res.Header.Get("Content-Type"); ct != "image/png" {
		t.Errorf("variant %s: content type %q", pic.Src, ct)
	}
	if n := variants.puts.Load(); n != puts {
		t.Errorf("serving a prewarmed variant encoded it again (%d -> %d puts)", puts, n)
	}
}

type countingVariants struct {
	images.VariantStore
	puts atomic.Int32
}

func (c *countingVariants) Put(ctx context.Context, key images.VariantKey, r io.Reader, info images.Info) error {
	c.puts.Add(1)
	return c.VariantStore.Put(ctx, key, r, info)
}

// fakeS3 is an in-memory S3 bucket over path-style requests. It insists on
// a SigV4 Authorization header; the s3 module's own tests check signatures.
type fakeS3 struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	reads   map[string]int
}

func newFakeS3(t *testing.T) *fakeS3 {
	f := &fakeS3{objects: map[string][]byte{}, reads: map[string]int{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeS3) gets(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[key]
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="+s3AccessKey+"/") {
		http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != "taskflow" {
		http.Error(w, "<Error><Code>NoSuchBucket</Code></Error>", http.StatusNotFound)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	modified := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat)
	switch {
	case r.Method == http.MethodGet && key == "":
		type object struct {
			Key          string
			Size         int
			LastModified string
		}
		var res struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []object
		}
		prefix := r.URL.Query().Get("prefix")
		for k, v := range f.objects {
			if strings.HasPrefix(k, prefix) {
				res.Contents = append(res.Contents, object{k, len(v), "2026-01-01T00:00:00.000Z"})
			}
		}
		sort.Slice(res.Contents, func(i, j int) bool { return res.Contents[i].Key < res.Contents[j].Key })
		w.Header().Set("Content-Type", "application/xml")
		xml.NewEncoder(w).Encode(res)
	case r.Method == http.MethodPut:
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.objects[key] = b
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		b, ok := f.objects[key]
		if !ok {
			http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set("Last-Modified", modified)
		if r.Method == http.MethodGet {
			f.reads[key]++
			w.Write(b)
		}
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// newFakePostmark accepts Postmark sends and records each message in out,
// so the tests read delivered mail the same way in every profile.
func newFakePostmark(t *testing.T, out *mail.OutboxMailer) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Postmark-Server-Token") != postmarkToken {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"ErrorCode":10,"Message":"bad token"}`)
			return
		}
		var p struct {
			From, To, Subject, TextBody, HtmlBody string
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			io.WriteString(w, `{"ErrorCode":402,"Message":"bad json"}`)
			return
		}
		msg := mail.Message{From: p.From, Subject: p.Subject, Text: p.TextBody, HTML: p.HtmlBody}
		if p.To != "" {
			msg.To = strings.Split(p.To, ", ")
		}
		if err := out.Send(r.Context(), msg); err != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			fmt.Fprintf(w, `{"ErrorCode":300,"Message":%q}`, err.Error())
			return
		}
		io.WriteString(w, `{"ErrorCode":0,"Message":"OK"}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fakeIdP is an OpenID Connect issuer that approves whoever login_hint
// names: discovery, JWKS, authorization with PKCE, and ES256 ID tokens.
type fakeIdP struct {
	*httptest.Server
	key *ecdsa.PrivateKey
	now func() time.Time

	mu    sync.Mutex
	codes map[string]grant
}

type grant struct {
	email, nonce, challenge, redirect string
}

func newFakeIdP(t *testing.T, now func() time.Time) *fakeIdP {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	idp := &fakeIdP{key: key, now: now, codes: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                idp.URL,
			"authorization_endpoint":                idp.URL + "/authorize",
			"token_endpoint":                        idp.URL + "/token",
			"jwks_uri":                              idp.URL + "/jwks",
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		pub := key.PublicKey
		b, _ := pub.Bytes()
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "EC", "crv": "P-256", "kid": "k1", "use": "sig", "alg": "ES256",
			"x": b64(b[1:33]), "y": b64(b[33:65]),
		}}})
	})
	mux.HandleFunc("GET /authorize", idp.authorize)
	mux.HandleFunc("POST /token", idp.token)
	idp.Server = httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	return idp
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (idp *fakeIdP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != oidcClientID || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" ||
		!slices.Contains(strings.Fields(q.Get("scope")), "openid") {
		http.Error(w, "bad authorization request", http.StatusBadRequest)
		return
	}
	code := rand.Text()
	idp.mu.Lock()
	idp.codes[code] = grant{email: q.Get("login_hint"), nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
	idp.mu.Unlock()
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	bq := back.Query()
	bq.Set("code", code)
	bq.Set("state", q.Get("state"))
	back.RawQuery = bq.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (idp *fakeIdP) token(w http.ResponseWriter, r *http.Request) {
	id, pass, ok := r.BasicAuth()
	if !ok || id != oidcClientID || pass != oidcClientSecret {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"invalid_client"}`)
		return
	}
	idp.mu.Lock()
	g, ok := idp.codes[r.PostFormValue("code")]
	delete(idp.codes, r.PostFormValue("code"))
	idp.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if !ok || r.PostFormValue("grant_type") != "authorization_code" || r.PostFormValue("redirect_uri") != g.redirect || b64(sum[:]) != g.challenge {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"invalid_grant"}`)
		return
	}
	now := idp.now()
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": "k1", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss": idp.URL, "sub": "idp|" + g.email, "aud": oidcClientID, "nonce": g.nonce,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		"email": g.email, "email_verified": true,
	})
	signing := b64(header) + "." + b64(claims)
	digest := sha256.Sum256([]byte(signing))
	rs, ss, err := ecdsa.Sign(rand.Reader, idp.key, digest[:])
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sig := make([]byte, 64)
	rs.FillBytes(sig[:32])
	ss.FillBytes(sig[32:])
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"id_token": signing + "." + b64(sig), "token_type": "Bearer"})
}

// signIn runs the browser's side of the sign-in flow through the app and
// the issuer, and returns the session cookie the app sets.
func (idp *fakeIdP) signIn(t *testing.T, tk *kit, email string) string {
	t.Helper()
	h := tk.App.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, appOrigin+"/auth/login?return_to=/boards/1", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("login: status %d: %s", rec.Code, rec.Body)
	}
	flow := onlyCookie(t, rec.Result())
	authURL, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	q := authURL.Query()
	q.Set("login_hint", email)
	authURL.RawQuery = q.Encode()

	client := *idp.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Get(authURL.String())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	callback := res.Header.Get("Location")
	if res.StatusCode != http.StatusFound || !strings.HasPrefix(callback, appOrigin+"/auth/callback?") {
		t.Fatalf("authorize: status %d, location %q", res.StatusCode, callback)
	}

	req := httptest.NewRequest(http.MethodGet, callback, nil)
	req.Header.Set("Cookie", flow)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/boards/1" {
		t.Fatalf("callback: status %d, location %q: %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge >= 0 && c.Value != "" {
			return c.Name + "=" + c.Value
		}
	}
	t.Fatalf("callback set no session cookie: %v", rec.Result().Cookies())
	return ""
}
