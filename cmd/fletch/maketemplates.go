package main

var moduleTemplates = []scaffoldFile{
	{"module.go", `// Package {{pkg}} is the {{pkg}} module.
package {{pkg}}

import (
	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/nock"
)

var _ fletch.Module = (*Module)(nil)

// Module is the {{pkg}} slice of the app.
type Module struct {
	svc *Service
}

// New returns the module. It reads and writes through db.
func New(db nock.DB) *Module {
	return &Module{svc: NewService(db)}
}

// Name implements fletch.Module.
func (m *Module) Name() string { return "{{pkg}}" }

// Service is the part of the module other modules may use.
func (m *Module) Service() *Service { return m.svc }

// Register implements fletch.Module.
func (m *Module) Register(a *fletch.App) error {
	m.routes(a)
	m.jobs(a)
	return nil
}
`},
	{"routes.go", `package {{pkg}}

import (
	"net/http"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"
)

func (m *Module) routes(a *fletch.App) {
	a.Router().Handle(http.MethodGet, "/{{pkg}}", http.HandlerFunc(m.index), router.WithName("{{pkg}}.index"))
}
`},
	{"handlers.go", `package {{pkg}}

import (
	"net/http"
	"strings"

	"{{module}}/{{layouts}}"
	"{{module}}/modules/{{pkg}}/views"
)

func (m *Module) index(w http.ResponseWriter, r *http.Request) {
	page := layouts.App{
		Title:    "{{Pkg}}",
		Children: views.Index{Title: "{{Pkg}}"},
	}
	var b strings.Builder
	if err := page.Render(r.Context(), &b); err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}
`},
	{"service.go", `package {{pkg}}

import (
	"context"

	"github.com/fletchhq/fletch/nock"
)

// Service is the module's public API: other modules import it, never the
// module's tables.
type Service struct {
	store store
}

// NewService returns a Service that works through db.
func NewService(db nock.DB) *Service {
	return &Service{store: store{db: db}}
}

// Count returns how many rows the module holds, up to 100.
func (s *Service) Count(ctx context.Context) (int, error) {
	rows, err := s.store.list(ctx, 100)
	return len(rows), err
}
`},
	{"schema/schema.go", `package schema

import "github.com/fletchhq/fletch/nock/schema"

// Tables are the tables this module owns. fletch db generate diffs them
// against database/migrations/snapshot.json, and fletch gen writes
// schema_gen.go from them into this package, which any package of the
// module may import.
var Tables = []*schema.TableDef{
	schema.Table("{{pkg}}",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Timestamps(),
	),
}
`},
	{"store.go", `package {{pkg}}

import (
	"context"

	"github.com/fletchhq/fletch/nock"

	"{{module}}/modules/{{pkg}}/schema"
)

// store is the module's data access. Only this module reads its tables.
type store struct {
	db nock.DB
}

func (s store) list(ctx context.Context, limit int) ([]schema.{{Gen}}Row, error) {
	return nock.All[schema.{{Gen}}Row](ctx, s.db,
		nock.Select(schema.{{Gen}}.AllColumns()...).From(schema.{{Gen}}).OrderBy(schema.{{Gen}}.ID.Desc()).Limit(limit))
}
`},
	{"views/index.go", `// Package views holds the templates of the {{pkg}} module.
package views

// Index is the {{pkg}} page body. Its template is index.crest.
type Index struct {
	Title string
}
`},
	{"views/index.crest", `<section>
  <h1>{i.Title}</h1>
</section>
`},
	{"jobs.go", `package {{pkg}}

import (
	"github.com/fletchhq/fletch"
)

// jobs registers the module's Quiver handlers. fletch make job adds to it.
func (m *Module) jobs(a *fletch.App) {
}
`},
	{"events.go", `package {{pkg}}

import (
	"context"

	"github.com/fletchhq/fletch/pubsub"
)

// Created is published when a {{pkg}} row is created. Other modules may
// subscribe to it; it carries ids, not rows.
type Created struct {
	ID int64
}

// CreatedTopic carries Created values as JSON.
var CreatedTopic = pubsub.NewTopic[Created]("{{pkg}}.created")

// PublishCreated tells every subscriber that a {{pkg}} row exists.
func PublishCreated(ctx context.Context, b pubsub.Broker, id int64) error {
	return pubsub.Publish(ctx, b, CreatedTopic, Created{ID: id})
}

// OnCreated calls fn for each Created event. With a group name the members
// of the group share the events, one member handling each, and an error
// from fn has the event redelivered; without one every subscriber gets
// every event. Groups need a broker that supports them: pubsub.Memory,
// pubsub/postgres, pubsub/nats, pubsub/sns, and pubsub/redis do.
func OnCreated(ctx context.Context, b pubsub.Broker, group string, fn func(context.Context, *pubsub.Message[Created]) error) (cancel func(), err error) {
	var opts []pubsub.SubscribeOption
	if group != "" {
		opts = append(opts, pubsub.WithGroup(group))
	}
	return pubsub.Subscribe(ctx, b, CreatedTopic, fn, opts...)
}
`},
	{"policy.go", `package {{pkg}}

// Policy decides who may act on {{pkg}}.
type Policy struct{}

// Allow reports whether the actor may perform action. It denies everything
// until you decide otherwise.
func (Policy) Allow(actorID int64, action string) bool { return false }
`},
	{"module_test.go", `package {{pkg}}_test

import (
	"os"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/testkit"

	"{{module}}/modules/{{pkg}}"
)

func newModule(t *testing.T) *{{pkg}}.Module {
	t.Helper()
	db := sqlite.Memory(t)
	if _, err := migrate.New(db.Database, os.DirFS("../../database/migrations")).Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	return {{pkg}}.New(db)
}

func TestIndexPage(t *testing.T) {
	m := newModule(t)
	tk := testkit.NewFor(t, func(d testkit.Deps) (*fletch.App, error) {
		app := fletch.New(d.Options()...)
		return app, app.Mount(m)
	})
	if body := tk.Get("/{{pkg}}").RequireStatus(200).Text(); !strings.Contains(body, "{{Pkg}}") {
		t.Fatalf("page = %q", body)
	}
}
`},
}

const handlerTemplate = `package {{pkg}}

import "net/http"

func (m *Module) {{camel}}(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("{{name}}\n"))
}
`

const liveGoTemplate = `package {{pkg}}

import (
	"context"

	"github.com/fletchhq/fletch/live"
)

// {{Name}} is a Live page. Its template is {{name}}.crest.
type {{Name}} struct {
	Count int
}

// Mount runs when a session starts.
func (c *{{Name}}) Mount(ctx *live.Ctx) error { return nil }

// Inc is an action the template calls with on:click.
func (c *{{Name}}) Inc(ctx context.Context) error {
	c.Count++
	return nil
}
`

const liveCrestTemplate = `<section>
  <p>Count: {c.Count}</p>
  <button on:click={c.Inc}>+</button>
</section>
`

const jobTemplate = `package {{pkg}}

import (
	"context"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

// {{Name}}Args is the payload of the {{pkg}}.{{name}} job.
type {{Name}}Args struct{}

// Kind names the job type.
func ({{Name}}Args) Kind() string { return "{{pkg}}.{{name}}" }

// Defaults are the queue, priority (1 is most urgent, 4 least), attempts,
// and timeout of every {{pkg}}.{{name}} job. Options to Enqueue override them.
func ({{Name}}Args) Defaults() quiver.JobDefaults {
	return quiver.JobDefaults{
		Queue:       quiver.DefaultQueue,
		Priority:    2,
		MaxAttempts: 5,
		Timeout:     time.Minute,
	}
}

func (m *Module) run{{Name}}(ctx context.Context, job *quiver.Job[{{Name}}Args]) error {
	return nil
}
`

const commandTemplate = `package commands

import (
	"context"
	"fmt"

	"github.com/fletchhq/fletch/cli"
)

// {{Name}} is the {{name}} command.
func {{Name}}() cli.Command {
	return cli.Command{
		Name:    "{{name}}",
		Summary: "Describe what {{name}} does",
		Usage:   "{{name}}",
		Run: func(ctx context.Context, c *cli.Context) error {
			_, err := fmt.Fprintln(c.Stdout, "{{name}}")
			return err
		},
	}
}
`

const policyType = `// {{Name}}Policy decides who may act on a {{name}}.
type {{Name}}Policy struct{}

// Allow reports whether the actor may perform action. It denies everything
// until you decide otherwise.
func ({{Name}}Policy) Allow(actorID int64, action string) bool { return false }
`

const seederTemplate = `package seeders

import (
	"context"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
)

func init() { Register(migrate.SeederFunc(seed{{Name}})) }

func seed{{Name}}(ctx context.Context, tx nock.Executor) error {
	return nil
}
`

const emailLayoutGoTemplate = `// Package emails holds the Crest email templates. Render one into
// mail.Message.HTML with mail.RenderHTML.
package emails

import "github.com/fletchhq/fletch/crest"

// Layout is the shell every email renders inside: a centered 600px table with
// inline styles, which email clients need. Its template is layout.crest.
type Layout struct {
	Title    string
	Children crest.Component
}
`

const emailLayoutCrestTemplate = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{l.Title}</title>
</head>
<body style="margin:0;padding:0;background-color:#f4f4f5;">
  <table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background-color:#f4f4f5;">
    <tr>
      <td align="center" style="padding:24px 12px;">
        <table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="max-width:600px;background-color:#ffffff;border-radius:6px;">
          <tr>
            <td style="padding:32px;font-family:-apple-system,Segoe UI,Helvetica,Arial,sans-serif;font-size:16px;line-height:1.5;color:#18181b;">
              <slot />
            </td>
          </tr>
        </table>
      </td>
    </tr>
  </table>
</body>
</html>
`

const emailGoTemplate = `package emails

// {{Name}} is the {{name}} email. Its template is {{name}}.crest.
type {{Name}} struct {
	Subject string
	Name    string
}
`

const emailCrestTemplate = `<Layout title={{{recv}}.Subject}>
  <h1 style="margin:0 0 16px;font-size:22px;">{{{recv}}.Subject}</h1>
  <p style="margin:0;">Hello, {{{recv}}.Name}.</p>
</Layout>
`
