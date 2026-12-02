// Package app wires TaskFlow: every Fletch subsystem, the routes, and the
// Live board. main uses it with a SQLite file and tests use it on the
// testkit fakes; the wiring is the same.
package app

import (
	"database/sql"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"time"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/elements/icon"
	"github.com/fletchhq/fletch/elements/img"
	"github.com/fletchhq/fletch/examples/taskflow/app/jobs"
	"github.com/fletchhq/fletch/examples/taskflow/app/policy"
	"github.com/fletchhq/fletch/examples/taskflow/app/presets"
	"github.com/fletchhq/fletch/examples/taskflow/public"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/images/prewarm"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/storage"
)

// Deps are the services the app runs on.
type Deps struct {
	// DB holds users, boards, and tasks, already migrated.
	DB *sql.DB
	// Sessions holds the login sessions: the cookie names one, and so does
	// a bearer token.
	Sessions auth.SessionStore
	// Queue runs the daily digest.
	Queue quiver.Queue
	// PubSub carries task changes between tabs.
	PubSub pubsub.Broker
	// Mailer sends the digest.
	Mailer mail.Mailer
	// Storage and Cache replace the Fletch defaults (disk uploads and an
	// in-process LRU) when set.
	Storage storage.Store
	Cache   cache.Cache
	// Assets and Images replace the embedded build output and the local
	// image pipeline when set. An image service that can prewarm variants
	// gets a prewarm job on Queue.
	Assets assets.Resolver
	Images images.Service
	// SignIn, when set, signs users in through an identity provider and is
	// the Authenticator the app reports. Its session subjects must be
	// TaskFlow user ids. Bearer tokens and the app's own cookie still work.
	SignIn SignIn
	// Now is the clock for relative due dates. Default: time.Now.
	Now func() time.Time
	// Secret signs the session cookie and the Live session ids. At least
	// auth.MinSecretLen bytes.
	Secret []byte
	// InsecureCookie drops the Secure flag of the session cookie, for local
	// development over plain HTTP.
	InsecureCookie bool
	// Live options for the board page, such as live.WithGrace.
	Live []live.Option
	// DevLogin adds GET /dev/login/{id}, which signs in as a user. Never
	// set it in production.
	DevLogin bool
}

// SignIn is an external sign-in flow, such as an OpenID Connect relying
// party. The app mounts it at /auth/login, /auth/callback, and
// /auth/logout.
type SignIn interface {
	auth.Authenticator
	LoginHandler() http.Handler
	CallbackHandler() http.Handler
	LogoutHandler() http.Handler
}

// New builds the app. It does no I/O.
func New(d Deps) (*fletch.App, error) {
	if d.DB == nil || d.Sessions == nil || d.Queue == nil || d.PubSub == nil || d.Mailer == nil {
		return nil, errors.New("taskflow: DB, Sessions, Queue, PubSub, and Mailer are required")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	authn, err := policy.NewAuthenticator(d.Sessions, d.Secret, auth.WithSecure(!d.InsecureCookie), auth.WithCookieClock(d.Now))
	if err != nil {
		return nil, fmt.Errorf("taskflow: %w", err)
	}
	if err := jobs.RegisterDigestSchedule(d.Queue, d.DB, d.Mailer); err != nil {
		return nil, fmt.Errorf("taskflow: %w", err)
	}
	resolver := d.Assets
	if resolver == nil {
		manifest, err := assets.ReadManifest(public.Dist())
		if err != nil {
			return nil, fmt.Errorf("taskflow: %w", err)
		}
		resolver = assets.NewFSResolver(public.Dist(), manifest)
	}
	imgs := d.Images
	if imgs == nil {
		imgs = images.New(images.WithPresets(presets.All...))
	}
	if err := prewarm.Register(d.Queue, imgs); err != nil && !errors.Is(err, prewarm.ErrNotPrewarmer) {
		return nil, fmt.Errorf("taskflow: %w", err)
	}
	var reported auth.Authenticator = authn
	opts := []fletch.Option{
		fletch.WithDB(d.DB),
		fletch.WithSessions(d.Sessions),
		fletch.WithQuiver(d.Queue),
		fletch.WithPubSub(d.PubSub),
		fletch.WithMailer(d.Mailer),
		fletch.WithAssets(resolver),
		fletch.WithImages(imgs),
		fletch.WithElements(icon.Element(), img.Element(img.Presets(presets.All...))),
	}
	if d.SignIn != nil {
		reported = d.SignIn
		mount, err := signInRoutes(d.SignIn)
		if err != nil {
			return nil, fmt.Errorf("taskflow: %w", err)
		}
		opts = append(opts, fletch.WithRoutes(mount))
	}
	opts = append(opts, fletch.WithAuth(reported), fletch.WithRoutes(routes(d, authn)))
	if d.Storage != nil {
		opts = append(opts, fletch.WithStorage(d.Storage))
	}
	if d.Cache != nil {
		opts = append(opts, fletch.WithCache(d.Cache))
	}
	return fletch.New(opts...), nil
}

// signInRoutes mounts the sign-in flow and reads its session ahead of the
// app's own authenticator, which keeps the user when it finds no
// credential of its own.
func signInRoutes(s SignIn) (func(*router.Router), error) {
	sameOrigin, err := auth.OriginProtection()
	if err != nil {
		return nil, err
	}
	return func(r *router.Router) {
		r.Use(auth.SessionMiddleware(s))
		r.Handle(http.MethodGet, "/auth/login", s.LoginHandler(), router.WithName("auth.login"))
		r.Handle(http.MethodGet, "/auth/callback", s.CallbackHandler(), router.WithName("auth.callback"))
		r.Handle(http.MethodPost, "/auth/logout", sameOrigin(s.LogoutHandler()), router.WithName("auth.logout"))
	}, nil
}

// layout wraps the dead render of a Live page in a document with the
// stylesheet from the asset manifest.
func layout(w io.Writer, r *http.Request, root []byte) error {
	css := html.EscapeString(crest.AssetURL(r.Context(), "app.css"))
	_, err := fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8">`+
		`<meta name="viewport" content="width=device-width, initial-scale=1"><title>TaskFlow</title>`+
		`<link rel="stylesheet" href="%s"></head><body>%s</body></html>`, css, root)
	return err
}
