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
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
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
	manifest, err := assets.ReadManifest(public.Dist())
	if err != nil {
		return nil, fmt.Errorf("taskflow: %w", err)
	}
	opts := []fletch.Option{
		fletch.WithDB(d.DB),
		fletch.WithSessions(d.Sessions),
		fletch.WithAuth(authn),
		fletch.WithQuiver(d.Queue),
		fletch.WithPubSub(d.PubSub),
		fletch.WithMailer(d.Mailer),
		fletch.WithAssets(assets.NewFSResolver(public.Dist(), manifest)),
		fletch.WithImages(images.New(images.WithPresets(presets.All...))),
		fletch.WithElements(icon.Element(), img.Element(img.Presets(presets.All...))),
		fletch.WithRoutes(routes(d, authn)),
	}
	if d.Storage != nil {
		opts = append(opts, fletch.WithStorage(d.Storage))
	}
	if d.Cache != nil {
		opts = append(opts, fletch.WithCache(d.Cache))
	}
	return fletch.New(opts...), nil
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
