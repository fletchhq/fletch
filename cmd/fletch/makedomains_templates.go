package main

// domainsModuleTemplates are the files of fletch make module domains: the
// domains table, a domains.Store over it, verification jobs, the ask and
// challenge routes, cache invalidation over domains.changed, and an admin
// resource.
var domainsModuleTemplates = []scaffoldFile{
	{"module.go", `// Package domains attaches customer-owned hosts to tenants. It stores them
// in the domains table, verifies their DNS in Quiver jobs, answers Caddy's
// on-demand TLS ask, and invalidates every replica's resolver cache over
// the domains.changed topic.
//
// Configure it with environment variables:
//
//	DOMAINS_TARGET     CNAME target for tenant subdomains, e.g. sites.platform.com
//	DOMAINS_IPV4       comma-separated ingress IPv4 addresses for apex domains
//	DOMAINS_IPV6       comma-separated ingress IPv6 addresses (only if IPv6 ingress works)
//	DOMAINS_ZONE       the platform's own zone; tenants cannot claim names under it
//	DOMAINS_ASK_TOKEN  the X-Ship-Ask-Token secret Ship's Caddy sends to the ask endpoint
package domains

import (
	"context"
	"net/netip"
	"os"
	"strings"

	"github.com/fletchhq/fletch"
	fdomains "github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/pubsub"
)

var _ fletch.Module = (*Module)(nil)

// Module is the domains slice of the app.
type Module struct {
	store    *Store
	resolver *fdomains.Resolver
	verifier *fdomains.Verifier
	life     fdomains.Lifecycle
	svc      *Service
	askToken string
	cancel   func()
}

// New returns the module. It reads and writes through db.
func New(db nock.DB) *Module {
	st := &Store{db: db}
	m := &Module{
		store:    st,
		resolver: fdomains.NewResolver(st),
		verifier: &fdomains.Verifier{
			Target: os.Getenv("DOMAINS_TARGET"),
			IPv4:   addrs(os.Getenv("DOMAINS_IPV4")),
			IPv6:   addrs(os.Getenv("DOMAINS_IPV6")),
		},
		askToken: os.Getenv("DOMAINS_ASK_TOKEN"),
	}
	m.svc = &Service{store: st, zone: os.Getenv("DOMAINS_ZONE")}
	return m
}

// Name implements fletch.Module.
func (m *Module) Name() string { return "domains" }

// Service is the part of the module other modules may use.
func (m *Module) Service() *Service { return m.svc }

// Resolver resolves request hosts to domains. Serve tenant pages behind
// its middleware on the catch-all host group:
//
//	a.Router().Host("*", m.Resolver().Middleware())
func (m *Module) Resolver() *fdomains.Resolver { return m.resolver }

// Register implements fletch.Module.
func (m *Module) Register(a *fletch.App) error {
	m.svc.queue, m.svc.bus = a.Quiver(), a.PubSub()
	m.routes(a)
	m.jobs(a)
	if err := m.schedule(a); err != nil {
		return err
	}
	cancel, err := OnChanged(context.Background(), a.PubSub(), "", func(_ context.Context, msg *pubsub.Message[Changed]) error {
		m.resolver.Invalidate(msg.Data.Host)
		return nil
	})
	if err != nil {
		return err
	}
	m.cancel = cancel
	a.OnShutdown(func(context.Context) error {
		m.cancel()
		return nil
	})
	return nil
}

func addrs(list string) []netip.Addr {
	var out []netip.Addr
	for _, s := range strings.Split(list, ",") {
		if a, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil {
			out = append(out, a)
		}
	}
	return out
}
`},
	{"routes.go", `package domains

import (
	"net/http"

	"github.com/fletchhq/fletch"
	fdomains "github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/router"
)

// routes registers host-agnostic endpoints, so every host reaches them:
// the on-demand TLS ask Caddy calls before issuing a certificate, and the
// token the verifier's HTTP probe fetches.
func (m *Module) routes(a *fletch.App) {
	ask := fdomains.AskHandler(m.resolver, fdomains.WithAskPeers(router.PrivateRanges...))
	if m.askToken != "" {
		ask = fdomains.AskHandler(m.resolver, fdomains.WithAskToken(m.askToken), fdomains.WithAskPeers(router.PrivateRanges...))
	}
	a.Router().Handle(http.MethodGet, "/_fletch/tls/ask", ask, router.WithName("domains.ask"))
	a.Router().Handle(http.MethodGet, fdomains.WellKnownPrefix+"{token}", fdomains.WellKnownHandler(m.resolver), router.WithName("domains.challenge"))
}
`},
	{"service.go", `package domains

import (
	"context"
	"errors"
	"time"

	fdomains "github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
)

var (
	// ErrTaken is returned when another tenant holds the host.
	ErrTaken = errors.New("domains: host belongs to another tenant")
	// ErrPlatformZone is returned for a host under DOMAINS_ZONE.
	ErrPlatformZone = errors.New("domains: host is under the platform's own zone")
)

// Service is the module's public API: other modules import it, never the
// module's table.
type Service struct {
	store *Store
	queue quiver.Queue
	bus   pubsub.Broker
	zone  string
}

// Add claims input for tenantID: it normalizes the name, stores it as
// pending_dns with a new ownership token, and enqueues its verification.
// Show the tenant the records from Records. Adding a host the tenant
// already holds returns it unchanged.
func (s *Service) Add(ctx context.Context, tenantID, input string) (fdomains.Domain, error) {
	host, apex, err := fdomains.Normalize(input)
	if err != nil {
		return fdomains.Domain{}, err
	}
	if s.zone != "" && fdomains.IsUnderZone(host, s.zone) {
		return fdomains.Domain{}, ErrPlatformZone
	}
	token, err := fdomains.GenerateToken()
	if err != nil {
		return fdomains.Domain{}, err
	}
	d := fdomains.Domain{Host: host, TenantID: tenantID, State: fdomains.StatePendingDNS, Apex: apex, Token: token, CreatedAt: time.Now().UTC()}
	if err := s.store.Create(ctx, d); errors.Is(err, ErrTaken) {
		have, lerr := s.store.Lookup(ctx, host)
		if lerr == nil && have.TenantID == tenantID {
			return have, nil
		}
		return fdomains.Domain{}, ErrTaken
	} else if err != nil {
		return fdomains.Domain{}, err
	}
	if err := s.Verify(ctx, tenantID, host); err != nil {
		return d, err
	}
	return d, PublishChanged(ctx, s.bus, host, d.State)
}

// Verify enqueues a verification of a tenant's domain now, for a tenant who
// just fixed DNS or wants a suspended domain back.
func (s *Service) Verify(ctx context.Context, tenantID, host string) error {
	if _, err := s.owned(ctx, tenantID, host); err != nil {
		return err
	}
	_, err := quiver.Enqueue(ctx, s.queue, VerifyDomainArgs{Host: host})
	return err
}

// Remove deletes a tenant's domain.
func (s *Service) Remove(ctx context.Context, tenantID, host string) error {
	d, err := s.owned(ctx, tenantID, host)
	if err != nil {
		return err
	}
	if err := s.store.Delete(ctx, d.Host); err != nil {
		return err
	}
	return PublishChanged(ctx, s.bus, d.Host, "")
}

// List returns a tenant's domains.
func (s *Service) List(ctx context.Context, tenantID string) ([]fdomains.Domain, error) {
	return s.store.ListTenant(ctx, tenantID)
}

func (s *Service) owned(ctx context.Context, tenantID, host string) (fdomains.Domain, error) {
	d, err := s.store.Lookup(ctx, host)
	if err == nil && d.TenantID != tenantID {
		return fdomains.Domain{}, fdomains.ErrNotFound
	}
	return d, err
}

// Record is a DNS record the tenant must publish.
type Record struct {
	Type, Name, Value string
}

// Records lists what the tenant publishes for d: the ownership TXT record,
// and a CNAME to target for a subdomain or A/AAAA records to the ingress
// addresses for an apex.
func Records(d fdomains.Domain, v *fdomains.Verifier) []Record {
	label := v.TXTLabel
	if label == "" {
		label = "_fletch-verify"
	}
	out := []Record{{"TXT", label + "." + d.Host, d.Token}}
	if !d.Apex && v.Target != "" {
		return append(out, Record{"CNAME", d.Host, v.Target})
	}
	for _, a := range v.IPv4 {
		out = append(out, Record{"A", d.Host, a.String()})
	}
	for _, a := range v.IPv6 {
		out = append(out, Record{"AAAA", d.Host, a.String()})
	}
	return out
}
`},
	{"store.go", `package domains

import (
	"context"
	"errors"
	"time"

	fdomains "github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/nock"

	"{{module}}/modules/domains/schema"
)

// Store is the domains table as a fdomains.Store and fdomains.Writer. Only
// this module reads the table.
type Store struct {
	db nock.DB
}

var (
	_ fdomains.Store  = (*Store)(nil)
	_ fdomains.Writer = (*Store)(nil)
)

// Lookup implements fdomains.Store.
func (s *Store) Lookup(ctx context.Context, host string) (fdomains.Domain, error) {
	row, err := nock.One[schema.DomainsRow](ctx, s.db,
		nock.Select(schema.Domains.AllColumns()...).From(schema.Domains).Where(schema.Domains.Host.Eq(host)))
	if errors.Is(err, nock.ErrNotFound) {
		return fdomains.Domain{}, fdomains.ErrNotFound
	}
	if err != nil {
		return fdomains.Domain{}, err
	}
	return fromRow(row), nil
}

// Save implements fdomains.Writer: it inserts d or replaces the row for
// d.Host.
func (s *Store) Save(ctx context.Context, d fdomains.Domain) error {
	t := schema.Domains
	q := nock.Insert(t).Row(newRow(d)).OnConflict(t.Host).DoUpdate(
		t.TenantID.SetExpr(nock.Excluded(t.TenantID)),
		t.State.SetExpr(nock.Excluded(t.State)),
		t.Apex.SetExpr(nock.Excluded(t.Apex)),
		t.Token.SetExpr(nock.Excluded(t.Token)),
		t.VerifiedAt.SetExpr(nock.Excluded(t.VerifiedAt)),
		t.CheckedAt.SetExpr(nock.Excluded(t.CheckedAt)),
		t.DegradedAt.SetExpr(nock.Excluded(t.DegradedAt)),
		t.Failures.SetExpr(nock.Excluded(t.Failures)),
		t.LastProblem.SetExpr(nock.Excluded(t.LastProblem)),
		t.UpdatedAt.SetExpr(nock.Excluded(t.UpdatedAt)),
	)
	_, err := nock.Exec(ctx, s.db, q)
	return err
}

// Create inserts d, or returns ErrTaken when a row for d.Host exists.
func (s *Store) Create(ctx context.Context, d fdomains.Domain) error {
	_, err := nock.Exec(ctx, s.db, nock.Insert(schema.Domains).Row(newRow(d)))
	if errors.Is(err, nock.ErrUniqueViolation) {
		return ErrTaken
	}
	return err
}

func newRow(d fdomains.Domain) schema.DomainsNew {
	now := time.Now().UTC()
	created := d.CreatedAt
	if created.IsZero() {
		created = now
	}
	return schema.DomainsNew{
		Host:        d.Host,
		TenantID:    d.TenantID,
		State:       string(d.State),
		Apex:        d.Apex,
		Token:       d.Token,
		VerifiedAt:  optTime(d.VerifiedAt),
		CheckedAt:   optTime(d.CheckedAt),
		DegradedAt:  optTime(d.DegradedAt),
		Failures:    nock.Some(int32(d.Failures)),
		LastProblem: nock.Some(d.LastProblem),
		CreatedAt:   nock.Some(created),
		UpdatedAt:   nock.Some(now),
	}
}

// Delete removes the row for host.
func (s *Store) Delete(ctx context.Context, host string) error {
	_, err := nock.Exec(ctx, s.db, nock.Delete(schema.Domains).Where(schema.Domains.Host.Eq(host)))
	return err
}

// ListTenant returns a tenant's domains, by host.
func (s *Store) ListTenant(ctx context.Context, tenantID string) ([]fdomains.Domain, error) {
	return s.list(ctx, nock.Select(schema.Domains.AllColumns()...).From(schema.Domains).
		Where(schema.Domains.TenantID.Eq(tenantID)).OrderBy(schema.Domains.Host.Asc()))
}

// ListStates returns the domains in any of states, by host.
func (s *Store) ListStates(ctx context.Context, states ...fdomains.State) ([]fdomains.Domain, error) {
	names := make([]string, len(states))
	for i, st := range states {
		names[i] = string(st)
	}
	return s.list(ctx, nock.Select(schema.Domains.AllColumns()...).From(schema.Domains).
		Where(schema.Domains.State.In(names...)).OrderBy(schema.Domains.Host.Asc()))
}

func (s *Store) list(ctx context.Context, q nock.Query) ([]fdomains.Domain, error) {
	rows, err := nock.All[schema.DomainsRow](ctx, s.db, q)
	if err != nil {
		return nil, err
	}
	out := make([]fdomains.Domain, len(rows))
	for i, r := range rows {
		out[i] = fromRow(r)
	}
	return out, nil
}

func fromRow(r schema.DomainsRow) fdomains.Domain {
	return fdomains.Domain{
		Host:        r.Host,
		TenantID:    r.TenantID,
		State:       fdomains.State(r.State),
		Apex:        r.Apex,
		Token:       r.Token,
		CreatedAt:   r.CreatedAt,
		VerifiedAt:  deref(r.VerifiedAt),
		CheckedAt:   deref(r.CheckedAt),
		DegradedAt:  deref(r.DegradedAt),
		Failures:    int(r.Failures),
		LastProblem: r.LastProblem,
	}
}

func optTime(t time.Time) nock.Optional[time.Time] {
	if t.IsZero() {
		return nock.Null[time.Time]()
	}
	return nock.Some(t)
}

func deref(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
`},
	{"schema/schema.go", `// Package schema declares the tables of the domains module.
package schema

import "github.com/fletchhq/fletch/nock/schema"

// Tables are the tables this module owns. fletch db generate diffs them
// against database/migrations/snapshot.json, and fletch gen writes
// schema_gen.go from them into this package.
var Tables = []*schema.TableDef{
	schema.Table("domains",
		schema.Col("host").Text().PrimaryKey(),
		schema.Col("tenant_id").Text().NotNull(),
		schema.Col("state").Text().NotNull().Check("state IN ('pending_dns', 'verified', 'active', 'degraded', 'suspended')"),
		schema.Col("apex").Bool().NotNull(),
		schema.Col("token").Text().NotNull(),
		schema.Col("verified_at").Timestamptz(),
		schema.Col("checked_at").Timestamptz(),
		schema.Col("degraded_at").Timestamptz(),
		schema.Col("failures").Int().NotNull().Default("0"),
		schema.Col("last_problem").Text().NotNull().Default("''"),
		schema.Timestamps(),
	).Index("tenant_id").Index("state"),
}
`},
	{"jobs.go", `package domains

import (
	"context"
	"errors"
	"time"

	"github.com/fletchhq/fletch"
	fdomains "github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/quiver"
)

// VerifyDomainArgs verifies one domain and steps it through its lifecycle.
type VerifyDomainArgs struct {
	Host string
}

// Kind names the job type.
func (VerifyDomainArgs) Kind() string { return "domains.verify" }

// Defaults make one pending verification per host.
func (a VerifyDomainArgs) Defaults() quiver.JobDefaults {
	return quiver.JobDefaults{
		Queue:       quiver.DefaultQueue,
		Priority:    2,
		MaxAttempts: 10,
		Timeout:     time.Minute,
		UniqueKey:   "domains.verify:" + a.Host,
		UniqueFor:   time.Hour,
	}
}

// RecheckDomainsArgs rechecks the routing of every active and degraded
// domain. schedule enqueues it every 6 hours.
type RecheckDomainsArgs struct{}

// Kind names the job type.
func (RecheckDomainsArgs) Kind() string { return "domains.recheck" }

// Defaults allow one recheck at a time.
func (RecheckDomainsArgs) Defaults() quiver.JobDefaults {
	return quiver.JobDefaults{
		Queue:       quiver.DefaultQueue,
		Priority:    3,
		MaxAttempts: 3,
		Timeout:     30 * time.Minute,
		UniqueKey:   "domains.recheck",
		UniqueFor:   time.Hour,
	}
}

// jobs registers the module's Quiver handlers. fletch make job adds to it.
func (m *Module) jobs(a *fletch.App) {
	quiver.Handle(a.Quiver(), m.runVerifyDomain)
	quiver.Handle(a.Quiver(), m.runRecheckDomains)
}

func (m *Module) schedule(a *fletch.App) error {
	return quiver.Schedule(a.Quiver(), "domains.recheck", quiver.Interval(6*time.Hour), func() RecheckDomainsArgs { return RecheckDomainsArgs{} })
}

// runVerifyDomain claims a pending or suspended domain and activates a
// verified one. A pending domain is retried after 1m, 5m, 15m, then hourly
// until it verifies or expires after 14 days, when it is deleted.
func (m *Module) runVerifyDomain(ctx context.Context, job *quiver.Job[VerifyDomainArgs]) error {
	d, err := m.store.Lookup(ctx, job.Args.Host)
	if errors.Is(err, fdomains.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if d.State != fdomains.StatePendingDNS && d.State != fdomains.StateSuspended && d.State != fdomains.StateVerified {
		return nil
	}
	now := time.Now().UTC()
	out, err := m.life.Advance(ctx, m.verifier, d, now)
	if err != nil {
		return quiver.Discard(err)
	}
	if err := m.apply(ctx, out); err != nil {
		return err
	}
	switch out.Domain.State {
	case fdomains.StatePendingDNS:
		if out.Expired {
			return nil
		}
		return quiver.Snooze(retryDelay(now.Sub(d.CreatedAt)))
	case fdomains.StateVerified:
		return quiver.Snooze(retryDelay(now.Sub(out.Domain.VerifiedAt)))
	case fdomains.StateActive:
		return nil
	}
	return nil
}

func (m *Module) runRecheckDomains(ctx context.Context, _ *quiver.Job[RecheckDomainsArgs]) error {
	ds, err := m.store.ListStates(ctx, fdomains.StateActive, fdomains.StateDegraded)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range ds {
		out, err := m.life.Rechecked(d, m.verifier.Verify(ctx, d), time.Now().UTC())
		if err == nil {
			err = m.apply(ctx, out)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// apply saves a lifecycle outcome, or deletes an expired domain, and
// publishes a state change so every replica's resolver drops the host.
func (m *Module) apply(ctx context.Context, out fdomains.Outcome) error {
	if out.Expired {
		if err := m.store.Delete(ctx, out.Domain.Host); err != nil {
			return err
		}
		return PublishChanged(ctx, m.svc.bus, out.Domain.Host, "")
	}
	if err := m.store.Save(ctx, out.Domain); err != nil {
		return err
	}
	if !out.Changed {
		return nil
	}
	return PublishChanged(ctx, m.svc.bus, out.Domain.Host, out.Domain.State)
}

func retryDelay(age time.Duration) time.Duration {
	switch {
	case age < 5*time.Minute:
		return time.Minute
	case age < 20*time.Minute:
		return 5 * time.Minute
	case age < time.Hour:
		return 15 * time.Minute
	}
	return time.Hour
}
`},
	{"events.go", `package domains

import (
	"context"

	fdomains "github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/pubsub"
)

// Changed is published when a domain is added, changes state, or is
// removed. It carries the host, not the row.
type Changed struct {
	Host  string
	State fdomains.State
}

// ChangedTopic carries Changed values as JSON.
var ChangedTopic = pubsub.NewTopic[Changed]("domains.changed")

// PublishChanged tells every replica to drop host from its resolver cache.
func PublishChanged(ctx context.Context, b pubsub.Broker, host string, st fdomains.State) error {
	return pubsub.Publish(ctx, b, ChangedTopic, Changed{Host: host, State: st})
}

// OnChanged calls fn for each Changed event. Without a group every
// subscriber gets every event, which cache invalidation needs.
func OnChanged(ctx context.Context, b pubsub.Broker, group string, fn func(context.Context, *pubsub.Message[Changed]) error) (cancel func(), err error) {
	var opts []pubsub.SubscribeOption
	if group != "" {
		opts = append(opts, pubsub.WithGroup(group))
	}
	return pubsub.Subscribe(ctx, b, ChangedTopic, fn, opts...)
}
`},
	{"policy.go", `package domains

// Policy decides who may act on domains.
type Policy struct{}

// Allow reports whether the actor may perform action. It denies everything
// until you decide otherwise.
func (Policy) Allow(actorID int64, action string) bool { return false }
`},
	{"module_test.go", `package domains

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch"
	fdomains "github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/domains/domainstest"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/testkit"
)

// newStore applies every module's schema to an in-memory database, so the
// test runs before fletch db generate has written a migration.
func newStore(t *testing.T) *Store {
	t.Helper()
	db := sqlite.Memory(t)
	s, err := diff.ParseProject("../..")
	if err != nil {
		t.Fatal(err)
	}
	res, err := diff.Generate(nil, s, diff.Options{Dialect: diff.SQLite})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrator(fstest.MapFS{"1_schema.sql": {Data: res.File()}}).Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	return &Store{db: db}
}

func TestStoreConformance(t *testing.T) {
	domainstest.RunWriterSuite(t, func(t *testing.T) domainstest.StoreWriter {
		t.Helper()
		return newStore(t)
	})
}

func newApp(t *testing.T) (*Module, *testkit.TK) {
	t.Helper()
	t.Setenv("DOMAINS_ZONE", "platform.test")
	t.Setenv("DOMAINS_ASK_TOKEN", "")
	st := newStore(t)
	m := New(st.db)
	tk := testkit.NewFor(t, func(d testkit.Deps) (*fletch.App, error) {
		app := fletch.New(d.Options()...)
		return app, app.Mount(m)
	})
	return m, tk
}

func ask(t *testing.T, tk *testkit.TK, domain, remote string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/_fletch/tls/ask?domain="+domain, nil)
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	tk.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestAddVerifyAndAsk(t *testing.T) {
	m, tk := newApp(t)
	ctx := t.Context()
	svc := m.Service()

	d, err := svc.Add(ctx, "t1", "https://Shop.Brand.com/")
	if err != nil || d.Host != "shop.brand.com" || d.State != fdomains.StatePendingDNS || d.Token == "" {
		t.Fatalf("Add = %+v, %v", d, err)
	}
	if again, err := svc.Add(ctx, "t1", "shop.brand.com"); err != nil || again.Token != d.Token {
		t.Fatalf("Add again = %+v, %v", again, err)
	}
	if _, err := svc.Add(ctx, "t2", "shop.brand.com"); !errors.Is(err, ErrTaken) {
		t.Fatalf("Add by another tenant = %v", err)
	}
	if _, err := svc.Add(ctx, "t1", "a.platform.test"); !errors.Is(err, ErrPlatformZone) {
		t.Fatalf("Add under the platform zone = %v", err)
	}
	if _, err := svc.Add(ctx, "t1", "10.0.0.1"); !errors.Is(err, fdomains.ErrInvalidHost) {
		t.Fatalf("Add IP = %v", err)
	}

	if code := ask(t, tk, "shop.brand.com", "10.0.0.5:1"); code != http.StatusNotFound {
		t.Fatalf("ask for a pending domain = %d", code)
	}
	if code := ask(t, tk, "shop.brand.com", "203.0.113.9:1"); code != http.StatusForbidden {
		t.Fatalf("ask from a public address = %d", code)
	}

	d.State = fdomains.StateVerified
	if err := m.store.Save(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := PublishChanged(ctx, tk.PubSub, d.Host, d.State); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for ask(t, tk, "shop.brand.com", "10.0.0.5:1") != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("domains.changed did not invalidate the resolver")
		}
		time.Sleep(10 * time.Millisecond)
	}

	list, err := svc.List(ctx, "t1")
	if err != nil || len(list) != 1 || list[0].Host != d.Host {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if err := svc.Remove(ctx, "t2", d.Host); !errors.Is(err, fdomains.ErrNotFound) {
		t.Fatalf("Remove by another tenant = %v", err)
	}
	if err := svc.Remove(ctx, "t1", d.Host); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.Lookup(ctx, d.Host); !errors.Is(err, fdomains.ErrNotFound) {
		t.Fatalf("Lookup after Remove = %v", err)
	}
}

func TestVerifyJobExpiresAbandonedDomain(t *testing.T) {
	m, _ := newApp(t)
	ctx := t.Context()
	m.verifier.Target = "sites.platform.test"
	m.verifier.Resolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("offline")
	}}
	old := fdomains.Domain{Host: "gone.brand.com", TenantID: "t1", State: fdomains.StatePendingDNS, Token: "x", CreatedAt: time.Now().Add(-15 * 24 * time.Hour)}
	if err := m.store.Save(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := m.runVerifyDomain(ctx, &quiver.Job[VerifyDomainArgs]{Args: VerifyDomainArgs{Host: old.Host}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.Lookup(ctx, old.Host); !errors.Is(err, fdomains.ErrNotFound) {
		t.Fatalf("expired domain still stored: %v", err)
	}
}

func TestRetryDelay(t *testing.T) {
	for age, want := range map[time.Duration]time.Duration{0: time.Minute, 10 * time.Minute: 5 * time.Minute, 30 * time.Minute: 15 * time.Minute, 48 * time.Hour: time.Hour} {
		if got := retryDelay(age); got != want {
			t.Errorf("retryDelay(%v) = %v, want %v", age, got, want)
		}
	}
}
`},
	{"admin_domains.go", `package domains

import (
	"fmt"
	"time"

	"github.com/fletchhq/fletch/admin"

	"{{module}}/modules/domains/schema"
)

// DomainsResource is the admin resource over the domains table. Tenants add
// domains through Service.Add, which normalizes the name and makes the
// token; staff use the panel to inspect them and change their state. A
// change made here reaches every resolver within its positive TTL (60s).
func DomainsResource() *admin.Resource[schema.DomainsRow, string] {
	return admin.NewResource("domains", admin.NockRepo[schema.DomainsRow](schema.Domains, schema.Domains.Host, admin.Unscoped(), admin.Version(schema.Domains.UpdatedAt)),
		admin.Labels("Domain", "Domains"), admin.Kind("domains")).
		Key(func(r *schema.DomainsRow) string { return r.Host }).
		Title(func(r *schema.DomainsRow) string { return r.Host }).
		Subtitle(func(r *schema.DomainsRow) string { return fmt.Sprintf("tenant %s", r.TenantID) }).
		Fields(
			admin.Text("host", admin.Get(func(r *schema.DomainsRow) string { return r.Host })).Col(schema.Domains.Host).CreateOnly().Required().Sortable(),
			admin.Text("tenant_id", admin.Get(func(r *schema.DomainsRow) string { return r.TenantID })).Col(schema.Domains.TenantID).Required().Sortable(),
			admin.Status("state", admin.Get(func(r *schema.DomainsRow) string { return r.State }), admin.Opt("pending_dns", "Pending DNS"), admin.Opt("verified", "Verified"), admin.Opt("active", "Active"), admin.Opt("degraded", "Degraded"), admin.Opt("suspended", "Suspended")).Editable().Col(schema.Domains.State).Required().Sortable(),
			admin.Toggle("apex", admin.Get(func(r *schema.DomainsRow) bool { return r.Apex })).Col(schema.Domains.Apex),
			admin.Text("token", admin.Get(func(r *schema.DomainsRow) string { return r.Token })).Col(schema.Domains.Token).Required().HideFromIndex(),
			admin.Number("failures", admin.Get(func(r *schema.DomainsRow) int32 { return r.Failures })).Col(schema.Domains.Failures).ExceptOnForms(),
			admin.Text("last_problem", admin.Get(func(r *schema.DomainsRow) string { return r.LastProblem })).Col(schema.Domains.LastProblem).ExceptOnForms(),
			admin.DateTime("verified_at", admin.GetNull(func(r *schema.DomainsRow) *time.Time { return r.VerifiedAt })).Col(schema.Domains.VerifiedAt).Nullable().ExceptOnForms(),
			admin.DateTime("checked_at", admin.GetNull(func(r *schema.DomainsRow) *time.Time { return r.CheckedAt })).Col(schema.Domains.CheckedAt).Nullable().ExceptOnForms(),
			admin.DateTime("degraded_at", admin.GetNull(func(r *schema.DomainsRow) *time.Time { return r.DegradedAt })).Col(schema.Domains.DegradedAt).Nullable().ExceptOnForms().HideFromIndex(),
			admin.DateTime("created_at", admin.Get(func(r *schema.DomainsRow) time.Time { return r.CreatedAt })).Col(schema.Domains.CreatedAt).ExceptOnForms(),
			admin.DateTime("updated_at", admin.Get(func(r *schema.DomainsRow) time.Time { return r.UpdatedAt })).Col(schema.Domains.UpdatedAt).ExceptOnForms().HideFromIndex(),
		)
}
`},
	{"admin_domains_test.go", `package domains

import (
	"net/http"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/auth/rbac"
)

// newDomainsAdmin serves the module's admin resources at /admin for ed, who
// may manage domains, and gus, who may only open the panel.
func newDomainsAdmin(t *testing.T) (*admintest.Client, *Store) {
	t.Helper()
	st := newStore(t)
	pol, err := rbac.NewPolicy(
		rbac.Role{Name: "editor", Permissions: []rbac.Permission{"admin:access", "*"}},
		rbac.Role{Name: "guest", Permissions: []rbac.Permission{"admin:access"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	p := admin.New("admin", admin.WithDB(st.db), admin.WithState(admin.MemoryState()), admin.WithPolicy(pol), admin.WithAuth(admintest.Auth()),
		admin.WithCSRFSecret([]byte("domains-admin-test-csrf-secret-0123456789")),
		admin.WithSubject(admintest.Subjects(map[string]rbac.Subject{
			"ed":  {Roles: []string{"editor"}},
			"gus": {Roles: []string{"guest"}},
		})))
	if err := p.Register(AdminResources()...); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, r := range p.Routes() {
		mux.Handle(r.Prefix, r.Handler)
	}
	return admintest.New(t, mux), st
}

func TestDomainsAdmin(t *testing.T) {
	c, st := newDomainsAdmin(t)
	ed := c.As("ed")
	f := ed.Live("/admin/domains/new").Push("form.save", map[string]any{
		"host":      "manual.brand.com",
		"tenant_id": "t1",
		"state":     "pending_dns",
		"apex":      "false",
		"token":     "tok",
	})
	if !strings.HasPrefix(f.Redirect, "/admin/domains/manual.brand.com") || f.Err != nil {
		t.Fatalf("create: %+v", f)
	}
	if res := ed.Get("/admin/domains"); res.Status != http.StatusOK || !strings.Contains(res.Body, "manual.brand.com") {
		t.Fatalf("index: %d", res.Status)
	}
	f = ed.Live("/admin/domains/manual.brand.com/edit").Push("form.save", map[string]any{
		"tenant_id": "t1",
		"state":     "suspended",
		"apex":      "false",
		"token":     "tok",
	})
	if f.Err != nil {
		t.Fatalf("suspend: %+v", f)
	}
	if d, err := st.Lookup(t.Context(), "manual.brand.com"); err != nil || d.State != "suspended" {
		t.Fatalf("after suspend: %+v, %v", d, err)
	}
	if res := ed.Post("/admin/domains/manual.brand.com/delete", nil); res.Status != http.StatusSeeOther {
		t.Fatalf("delete: %d", res.Status)
	}

	gus := c.As("gus")
	for _, p := range []string{"/admin/domains", "/admin/domains/new"} {
		if res := gus.Get(p); res.Status != http.StatusForbidden {
			t.Errorf("GET %s as a guest = %d, want 403", p, res.Status)
		}
	}
}
`},
}
