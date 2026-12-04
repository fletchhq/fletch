// Command admin runs the shop back office on SQLite at http://localhost:8080/admin,
// with refunds queued to an in-memory payment gateway.
//
// Everyone is signed in as an owner: the demo authenticator is for local use
// only. A real app uses fletch.WithAuth with its session authenticator.
package main

import (
	"context"
	"log"
	"net/http"
	"os"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/examples/admin/shop"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
)

var _ fletch.AdminPanel = (*admin.Panel)(nil)

type demoAuth struct{}

func (demoAuth) Authenticate(*http.Request) (string, error) { return "demo", nil }
func (demoAuth) Describe() auth.Description                 { return auth.Description{Provider: "demo"} }

func main() {
	ctx := context.Background()
	db, err := sqlite.Open("file::memory:?cache=shared")
	if err != nil {
		log.Fatal(err)
	}
	if err := shop.Migrate(ctx, db.StdDB(), nock.SQLite); err != nil {
		log.Fatal(err)
	}
	if err := shop.Seed(ctx, db); err != nil {
		log.Fatal(err)
	}
	panel, err := shop.NewPanel(db.StdDB(), nock.SQLite, admin.WithSubject(func(context.Context, string) (rbac.Subject, error) {
		return rbac.Subject{Roles: []string{"owner"}, Attrs: map[string]any{"name": "Demo Owner"}}, nil
	}))
	if err != nil {
		log.Fatal(err)
	}
	csrf, err := fletch.CSRF([]byte(envOr("CSRF_SECRET", "demo-csrf-secret-change-me-0123456789")))
	if err != nil {
		log.Fatal(err)
	}
	app := fletch.New(fletch.WithNock(db), fletch.WithAuth(demoAuth{}),
		fletch.WithImageOptions(images.WithAuthorizer(admin.ImageAuthorizer(nil))))
	shop.RegisterJobs(app.Quiver(), db, &shop.MemoryGateway{})
	app.Use(csrf)
	if err := fletch.MountAdmin(app, panel); err != nil {
		log.Fatal(err)
	}
	if err := app.ListenAndServe(ctx, envOr("FLETCH_ADDR", "127.0.0.1:8080")); err != nil {
		log.Fatal(err)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
