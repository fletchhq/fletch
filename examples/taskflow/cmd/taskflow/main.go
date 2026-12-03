// Command taskflow runs the TaskFlow reference app.
//
//	TASKFLOW_DEV=1 TASKFLOW_SEED=1 go run ./cmd/taskflow
//
// then open http://localhost:8080/dev/login/1. Without TASKFLOW_DEV there
// is no login page: sessions come from your own sign-in code.
//
// Settings: FLETCH_ADDR, PORT, or TASKFLOW_ADDR (first one set wins;
// default :8080), TASKFLOW_DB (default
// taskflow.db), TASKFLOW_SECRET (32 or more bytes; random when unset, which
// signs everyone out on restart), TASKFLOW_SMTP_HOST, TASKFLOW_SMTP_PORT,
// TASKFLOW_SMTP_USER, TASKFLOW_SMTP_PASSWORD, TASKFLOW_SEED, TASKFLOW_DEV.
//
// TASKFLOW_SWAP=1 runs the same handlers and templates on the 1% providers:
// import-map assets behind a CDN, imgproxy, S3, Redis cache and sessions,
// OpenID Connect sign-in, and Postmark. They read the settings in
// swapSettings. With --fletch-inspect, unset settings take placeholders and
// nothing is dialed.
package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/oidc"
	authredis "github.com/fletchhq/fletch/auth/redis"
	cacheredis "github.com/fletchhq/fletch/cache/redis"
	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/sqlite"
	"github.com/fletchhq/fletch/examples/taskflow/app"
	"github.com/fletchhq/fletch/examples/taskflow/app/presets"
	taskdb "github.com/fletchhq/fletch/examples/taskflow/db"
	"github.com/fletchhq/fletch/examples/taskflow/public"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/mail/postmark"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	quiversqlite "github.com/fletchhq/fletch/quiver/sqlite"
	"github.com/fletchhq/fletch/storage/s3"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Getenv); err != nil {
		log.Fatal(err)
	}
}

// inspecting reports whether args ask for the --fletch-inspect report.
func inspecting(args []string) bool {
	for _, a := range args {
		if a == "--fletch-inspect" || strings.HasPrefix(a, "--fletch-inspect=") {
			return true
		}
	}
	return false
}

// listenAddr is where the server listens: FLETCH_ADDR (set by fletch dev),
// then PORT (a bare port gets a ":" prefix), then TASKFLOW_ADDR, then :8080.
func listenAddr(getenv func(string) string) string {
	if v := getenv("FLETCH_ADDR"); v != "" {
		return v
	}
	if v := getenv("PORT"); v != "" {
		if _, err := strconv.Atoi(v); err == nil {
			return ":" + v
		}
		return v
	}
	if v := getenv("TASKFLOW_ADDR"); v != "" {
		return v
	}
	return ":8080"
}

// inspect prints the app's inspect report. It builds the app on an in-memory
// database and queue, so it reads and writes no file, and the swapped
// providers get an HTTP client that refuses every request, so it opens no
// socket.
func inspect(args []string, w io.Writer, getenv func(string) string) error {
	db, err := sqlite.Open(":memory:")
	if err != nil {
		return err
	}
	defer db.Close()
	d := app.Deps{
		DB:       db.DB,
		Sessions: auth.MemorySessions(),
		Queue:    quiver.Memory(),
		PubSub:   pubsub.Memory(),
		Mailer:   mail.Outbox(),
		Secret:   []byte(rand.Text() + rand.Text()),
	}
	if swapping(getenv) {
		env, err := swapEnv(getenv, true)
		if err != nil {
			return err
		}
		closeSwap, err := swap(&d, env, &http.Client{Transport: offline{}}, db.DB)
		if err != nil {
			return err
		}
		defer closeSwap()
	}
	a, err := app.New(d)
	if err != nil {
		return err
	}
	a.HandleInspectFlag(args, w)
	return nil
}

type offline struct{}

func (offline) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("taskflow: --fletch-inspect makes no network requests (%s %s)", r.Method, r.URL.Redacted())
}

func swapping(getenv func(string) string) bool {
	v := getenv("TASKFLOW_SWAP")
	return v != "" && v != "0"
}

// swapSettings are the settings of the swapped profile. A placeholder
// stands in for an unset setting in --fletch-inspect; serving needs every
// setting that is not optional.
var swapSettings = []struct {
	name, placeholder string
	optional          bool
}{
	{"TASKFLOW_CDN", "", true},
	{"TASKFLOW_IMGPROXY_URL", "https://imgproxy.example.invalid", false},
	{"TASKFLOW_IMGPROXY_KEY", "", true},  // hex, as imgproxy's IMGPROXY_KEY
	{"TASKFLOW_IMGPROXY_SALT", "", true}, // hex, as imgproxy's IMGPROXY_SALT
	{"TASKFLOW_S3_ENDPOINT", "https://s3.example.invalid", false},
	{"TASKFLOW_S3_BUCKET", "taskflow", false},
	{"TASKFLOW_S3_REGION", "us-east-1", true},
	{"TASKFLOW_S3_ACCESS_KEY", "", false},
	{"TASKFLOW_S3_SECRET_KEY", "", false},
	{"TASKFLOW_REDIS_URL", "redis://redis.example.invalid:6379/0", false},
	{"TASKFLOW_OIDC_ISSUER", "https://idp.example.invalid", false},
	{"TASKFLOW_OIDC_CLIENT_ID", "taskflow", false},
	{"TASKFLOW_OIDC_CLIENT_SECRET", "", false},
	{"TASKFLOW_OIDC_REDIRECT_URL", "https://taskflow.example.invalid/auth/callback", false},
	{"TASKFLOW_POSTMARK_TOKEN", "", false},
}

// swapEnv reads swapSettings. With placeholders, an unset setting reads as
// its placeholder; without, an unset required setting is an error.
func swapEnv(getenv func(string) string, placeholders bool) (func(string) string, error) {
	vals := map[string]string{}
	var missing []string
	for _, s := range swapSettings {
		v := getenv(s.name)
		switch {
		case v != "":
		case placeholders:
			v = s.placeholder
		case !s.optional:
			missing = append(missing, s.name)
		}
		vals[s.name] = v
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("TASKFLOW_SWAP needs %s", strings.Join(missing, ", "))
	}
	return func(name string) string { return vals[name] }, nil
}

// swap replaces the services of d with the 1% providers. A nil client
// leaves each provider its own. No constructor does I/O. The returned
// func closes the Redis pools.
func swap(d *app.Deps, env func(string) string, client *http.Client, db *sql.DB) (func(), error) {
	key, err := hex.DecodeString(env("TASKFLOW_IMGPROXY_KEY"))
	if err != nil {
		return nil, errors.New("TASKFLOW_IMGPROXY_KEY must be hex")
	}
	salt, err := hex.DecodeString(env("TASKFLOW_IMGPROXY_SALT"))
	if err != nil {
		return nil, errors.New("TASKFLOW_IMGPROXY_SALT must be hex")
	}
	s3Opts := []s3.Option{
		s3.Endpoint(env("TASKFLOW_S3_ENDPOINT")), s3.Bucket(env("TASKFLOW_S3_BUCKET")), s3.Region(env("TASKFLOW_S3_REGION")),
		s3.Credentials(env("TASKFLOW_S3_ACCESS_KEY"), env("TASKFLOW_S3_SECRET_KEY")),
	}
	postmarkOpts := []postmark.Option{postmark.Token(env("TASKFLOW_POSTMARK_TOKEN"))}
	oidcOpts := []oidc.Option{
		oidc.Issuer(env("TASKFLOW_OIDC_ISSUER")), oidc.ClientID(env("TASKFLOW_OIDC_CLIENT_ID")),
		oidc.ClientSecret(env("TASKFLOW_OIDC_CLIENT_SECRET")), oidc.RedirectURL(env("TASKFLOW_OIDC_REDIRECT_URL")),
		oidc.Scopes("email"), oidc.Secret(d.Secret), oidc.Secure(!d.InsecureCookie), oidc.UserMapper(userByEmail(db)),
	}
	if client != nil {
		s3Opts = append(s3Opts, s3.HTTPClient(client))
		postmarkOpts = append(postmarkOpts, postmark.HTTPClient(client))
		oidcOpts = append(oidcOpts, oidc.HTTPClient(client))
	}
	sessions := authredis.New(authredis.URL(env("TASKFLOW_REDIS_URL")), authredis.Prefix("taskflow:session:"))
	cache := cacheredis.New(cacheredis.URL(env("TASKFLOW_REDIS_URL")), cacheredis.Prefix("taskflow:cache:"))
	closeRedis := func() {
		cache.Close()
		sessions.Close()
	}
	signIn, err := oidc.New(append(oidcOpts, oidc.Sessions(sessions))...)
	if err != nil {
		closeRedis()
		return nil, err
	}
	var assetOpts []assets.Option
	if cdn := env("TASKFLOW_CDN"); cdn != "" {
		assetOpts = append(assetOpts, assets.WithCDN(cdn))
	}
	d.Sessions, d.Cache, d.SignIn = sessions, cache, signIn
	d.Storage = s3.New(s3Opts...)
	d.Mailer = postmark.New(postmarkOpts...)
	d.Assets = assets.ImportMap(public.Dist(), assetOpts...)
	d.Images = images.Imgproxy(env("TASKFLOW_IMGPROXY_URL"), key, salt, images.WithPresets(presets.All...))
	d.PrewarmPresets = map[string][]string{"avatars/": {"avatar"}, "cards/": {"card"}}
	return closeRedis, nil
}

// userByEmail signs a TaskFlow user in by the verified email of the ID
// token: session subjects must be TaskFlow user ids.
func userByEmail(db *sql.DB) oidc.MapUserFunc {
	return func(ctx context.Context, c oidc.Claims) (oidc.User, error) {
		if !c.EmailVerified {
			return oidc.User{}, auth.ErrForbidden
		}
		var id int64
		if err := db.QueryRowContext(ctx, `SELECT id FROM users WHERE email = ?`, c.Email).Scan(&id); err != nil {
			return oidc.User{}, fmt.Errorf("%w: %s", auth.ErrForbidden, c.Email)
		}
		return oidc.User{Subject: strconv.FormatInt(id, 10)}, nil
	}
}

func run(args []string, stdout io.Writer, getenv func(string) string) error {
	if inspecting(args) {
		return inspect(args, stdout, getenv)
	}
	var swapCfg func(string) string
	if swapping(getenv) {
		var err error
		if swapCfg, err = swapEnv(getenv, false); err != nil {
			return err
		}
	}
	db, err := sqlite.Open(env("TASKFLOW_DB", "taskflow.db"))
	if err != nil {
		return err
	}
	defer db.Close()

	secret := []byte(os.Getenv("TASKFLOW_SECRET"))
	if len(secret) == 0 {
		secret = []byte(rand.Text() + rand.Text())
		log.Print("TASKFLOW_SECRET is not set: using a random one, so sessions end when the server stops")
	}
	var mailer mail.Mailer = mail.Outbox()
	if host := os.Getenv("TASKFLOW_SMTP_HOST"); host != "" {
		port, _ := strconv.Atoi(os.Getenv("TASKFLOW_SMTP_PORT"))
		mailer = mail.SMTP(mail.SMTPConfig{Host: host, Port: port, Username: os.Getenv("TASKFLOW_SMTP_USER"), Password: os.Getenv("TASKFLOW_SMTP_PASSWORD")})
	} else if swapCfg == nil {
		log.Print("TASKFLOW_SMTP_HOST is not set: digests go to an in-memory outbox")
	}
	dev := os.Getenv("TASKFLOW_DEV") != ""
	queue := quiversqlite.New(db.DB)

	d := app.Deps{
		DB:             db.DB,
		Sessions:       auth.DBSessions(db.DB),
		Queue:          queue,
		PubSub:         pubsub.Memory(),
		Mailer:         mailer,
		Secret:         secret,
		InsecureCookie: dev,
		DevLogin:       dev,
	}
	if swapCfg != nil {
		closeSwap, err := swap(&d, swapCfg, nil, db.DB)
		if err != nil {
			return err
		}
		defer closeSwap()
	}
	a, err := app.New(d)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if _, err := data.MigrateDir(ctx, db.DB, taskdb.Migrations()); err != nil {
		return err
	}
	if os.Getenv("TASKFLOW_SEED") != "" {
		if err := app.Seed(ctx, db.DB); err != nil {
			return err
		}
	}

	go func() {
		if err := queue.Run(ctx); err != nil {
			log.Printf("queue stopped: %v", err)
		}
	}()
	srv := &http.Server{Addr: listenAddr(os.Getenv), Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "taskflow listening on %s\n", ln.Addr())
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
