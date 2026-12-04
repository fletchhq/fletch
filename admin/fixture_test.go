package admin_test

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
)

// order is a read-only resource over a custom repository, scoped by the
// partner attribute of the subject.
type order struct {
	ID, Number, Status, Buyer, Partner string
	TotalCents, MarginCents            int64
	Lines                              int
	PlacedAt                           time.Time
}

type orderRepo struct{ rows []order }

func partnerScope(ctx context.Context) (string, bool) {
	s, _ := rbac.SubjectFrom(ctx)
	p, ok := s.Attrs["partner"].(string)
	return p, ok
}

func (r *orderRepo) visible(ctx context.Context) []order {
	p, scoped := partnerScope(ctx)
	var out []order
	for _, o := range r.rows {
		if !scoped || o.Partner == p {
			out = append(out, o)
		}
	}
	return out
}

func (r *orderRepo) List(ctx context.Context, q admin.ListQuery) (admin.Page[order], error) {
	rows := r.visible(ctx)
	if q.Search != "" {
		rows = slices.DeleteFunc(rows, func(o order) bool {
			s := strings.ToLower(q.Search)
			return !strings.Contains(strings.ToLower(o.Number), s) && !strings.Contains(strings.ToLower(o.Buyer), s)
		})
	}
	slices.SortStableFunc(rows, func(a, b order) int {
		for _, k := range q.Sort {
			var c int
			switch k.Key {
			case "total":
				c = cmp.Compare(a.TotalCents, b.TotalCents)
			case "number":
				c = cmp.Compare(a.Number, b.Number)
			case "placed_at":
				c = a.PlacedAt.Compare(b.PlacedAt)
			}
			if k.Desc {
				c = -c
			}
			if c != 0 {
				return c
			}
		}
		return cmp.Compare(a.ID, b.ID)
	})
	total := int64(len(rows))
	lo := min(q.Offset(), len(rows))
	hi := min(lo+q.PerPage, len(rows))
	return admin.NewPage(rows[lo:hi], q, total), nil
}

func (r *orderRepo) Find(ctx context.Context, id string) (order, error) {
	for _, o := range r.visible(ctx) {
		if o.ID == id {
			return o, nil
		}
	}
	return order{}, admin.ErrNotFound
}

var orderStatus = []admin.Option{
	admin.Opt("paid", "Paid").Tone(admin.Info),
	admin.Opt("shipped", "Shipped").Tone(admin.Success),
	admin.Opt("refunded", "Refunded").Tone(admin.Danger),
}

func orderResource(repo *orderRepo, refunds *[]string, opts ...admin.ResourceOption) *admin.Resource[order, string] {
	return admin.NewResource("orders", repo, append([]admin.ResourceOption{admin.Labels("Order", "Orders"), admin.Icon("receipt"),
		admin.InGroup("Commerce"), admin.Kind("order"), admin.DefaultSort("placed_at", true), admin.PerPage(10, 5, 10)}, opts...)...).
		Key(func(o *order) string { return o.ID }).
		Title(func(o *order) string { return "#" + o.Number }).
		Subtitle(func(o *order) string { return o.Buyer }).
		Fields(
			admin.Text("number", admin.Get(func(o *order) string { return o.Number })).Sortable().Searchable(),
			admin.Status("status", admin.Get(func(o *order) string { return o.Status }), orderStatus...),
			admin.Text("buyer", admin.Get(func(o *order) string { return o.Buyer })).Searchable(),
			admin.Money("total", admin.Get(func(o *order) int64 { return o.TotalCents }), "USD").Sortable(),
			admin.Money("margin", admin.Get(func(o *order) int64 { return o.MarginCents }), "USD").
				Can("order:see-margin").Sensitive(),
			admin.Number("lines", admin.Get(func(o *order) int { return o.Lines })),
			admin.DateTime("placed_at", admin.Get(func(o *order) time.Time { return o.PlacedAt })).Sortable(),
		).
		Actions(
			admin.Action[order, string, struct{}]("refund", "Refund").
				When(func(_ context.Context, o *order) bool { return o.Status == "paid" }).
				Confirm("Refund this order?").Destructive().
				Run(func(ctx context.Context, rows []*order, _ struct{}, run admin.RunInfo) (admin.Result, error) {
					*refunds = append(*refunds, rows[0].ID)
					return admin.Toastf("Refunded #%s", rows[0].Number), nil
				}),
		)
}

// widget is a writable resource over an in-memory repository with
// transactions, so tests can watch writes and audit events commit or roll
// back together.
type widget struct {
	ID         int64
	Name, SKU  string
	Status     string
	Notes      string
	PriceCents int64
	Active     bool
	Kind       string
	Variant    string
	Extra      string
	Tags       []string
	Meta       []byte
	Secret     string
	Locked     bool
	Released   time.Time
	Version    int
}

type store struct {
	mu      sync.Mutex
	widgets map[int64]widget
	nextID  int64
	events  []audit.Event
	failAud bool
	failW   bool
	changes [][]string
}

type memTx struct {
	s       *store
	widgets map[int64]widget
	events  []audit.Event
}

func (s *store) runTx(ctx context.Context, fn func(context.Context, any) error) error {
	s.mu.Lock()
	tx := &memTx{s: s, widgets: map[int64]widget{}}
	for k, v := range s.widgets {
		tx.widgets[k] = v
	}
	s.mu.Unlock()
	if err := fn(ctx, tx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.widgets = tx.widgets
	s.events = append(s.events, tx.events...)
	return nil
}

func (tx *memTx) Record(_ context.Context, e audit.Event) error {
	if tx.s.failAud {
		return errors.New("audit store down")
	}
	tx.events = append(tx.events, e)
	return nil
}

func (s *store) Events() []audit.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

type widgetRepo struct{ s *store }

func (r widgetRepo) all(ctx context.Context) map[int64]widget {
	if tx, ok := admin.CurrentTx(ctx).(*memTx); ok {
		return tx.widgets
	}
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	out := map[int64]widget{}
	for k, v := range r.s.widgets {
		out[k] = v
	}
	return out
}

func (r widgetRepo) List(ctx context.Context, q admin.ListQuery) (admin.Page[widget], error) {
	var rows []widget
	for _, w := range r.all(ctx) {
		if q.Search == "" || strings.Contains(strings.ToLower(w.Name), strings.ToLower(q.Search)) {
			rows = append(rows, w)
		}
	}
	slices.SortFunc(rows, func(a, b widget) int { return cmp.Compare(a.ID, b.ID) })
	lo := min(q.Offset(), len(rows))
	hi := min(lo+q.PerPage, len(rows))
	return admin.NewPage(rows[lo:hi], q, int64(len(rows))), nil
}

func (r widgetRepo) Find(ctx context.Context, id int64) (widget, error) {
	w, ok := r.all(ctx)[id]
	if !ok {
		return widget{}, admin.ErrNotFound
	}
	return w, nil
}

func apply(w *widget, ch admin.Changes) {
	if v, ok, _ := admin.Change[string](ch, "name"); ok {
		w.Name = v
	}
	if v, ok, _ := admin.Change[string](ch, "sku"); ok {
		w.SKU = v
	}
	if v, ok, _ := admin.Change[string](ch, "notes"); ok {
		w.Notes = v
	}
	if v, ok, _ := admin.Change[int64](ch, "price_cents"); ok {
		w.PriceCents = v
	}
	if v, ok, _ := admin.Change[bool](ch, "active"); ok {
		w.Active = v
	}
	if v, ok, _ := admin.Change[string](ch, "kind"); ok {
		w.Kind = v
	}
	if v, ok, _ := admin.Change[string](ch, "variant"); ok {
		w.Variant = v
	}
	if v, ok, _ := admin.Change[string](ch, "extra"); ok {
		w.Extra = v
	}
	if v, ok, _ := admin.Change[[]string](ch, "tags"); ok {
		w.Tags = v
	}
	if v, ok, _ := admin.Change[[]byte](ch, "meta"); ok {
		w.Meta = v
	}
	if v, ok, _ := admin.Change[string](ch, "secret"); ok {
		w.Secret = v
	}
}

func (r widgetRepo) Create(ctx context.Context, ch admin.Changes) (int64, error) {
	tx := admin.CurrentTx(ctx).(*memTx)
	if r.s.failW {
		return 0, errors.New("disk full")
	}
	r.s.changes = append(r.s.changes, ch.Names())
	r.s.nextID++
	w := widget{ID: r.s.nextID}
	apply(&w, ch)
	tx.widgets[w.ID] = w
	return w.ID, nil
}

func (r widgetRepo) Update(ctx context.Context, id int64, ch admin.Changes) error {
	tx := admin.CurrentTx(ctx).(*memTx)
	if r.s.failW {
		return errors.New("disk full")
	}
	w, ok := tx.widgets[id]
	if !ok {
		return admin.ErrNotFound
	}
	if w.Locked {
		return admin.ErrConflict
	}
	r.s.changes = append(r.s.changes, ch.Names())
	apply(&w, ch)
	w.Version++
	tx.widgets[id] = w
	return nil
}

func (r widgetRepo) Delete(ctx context.Context, id int64) error {
	tx := admin.CurrentTx(ctx).(*memTx)
	if _, ok := tx.widgets[id]; !ok {
		return admin.ErrNotFound
	}
	delete(tx.widgets, id)
	return nil
}

var variants = map[string][]admin.Option{
	"bolt": {admin.Opt("m4", "M4"), admin.Opt("m6", "M6")},
	"nut":  {admin.Opt("hex", "Hex"), admin.Opt("wing", "Wing")},
}

func widgetResource(s *store) *admin.Resource[widget, int64] {
	return admin.NewResource("widgets", widgetRepo{s}, admin.Labels("Widget", "Widgets"), admin.InGroup("Catalog")).
		Key(func(w *widget) int64 { return w.ID }).
		Title(func(w *widget) string { return w.Name }).
		Fields(
			admin.Text("name", admin.Get(func(w *widget) string { return w.Name })).Required().MaxLen(40).Searchable(),
			admin.Text("sku", admin.Get(func(w *widget) string { return w.SKU })).Label("SKU").Pattern(`^[A-Z0-9-]+$`),
			admin.Money("price_cents", admin.Get(func(w *widget) int64 { return w.PriceCents }), "USD").Label("Price").Min(0).AuditValues(),
			admin.Toggle("active", admin.Get(func(w *widget) bool { return w.Active })),
			admin.Select("kind", admin.Get(func(w *widget) string { return w.Kind }), admin.Opt("bolt", "Bolt"), admin.Opt("nut", "Nut")),
			admin.Select("variant", admin.Get(func(w *widget) string { return w.Variant })).
				DependsOn("kind").
				OptionsFunc(func(_ context.Context, vals admin.Values) ([]admin.Option, error) {
					k, _ := admin.ValueOf[string](vals, "kind")
					return variants[k], nil
				}),
			admin.Text("extra", admin.Get(func(w *widget) string { return w.Extra })).
				DependsOn("active").
				VisibleWhen(func(_ context.Context, vals admin.Values) bool {
					on, _ := admin.ValueOf[bool](vals, "active")
					return on
				}),
			admin.Tags("tags", admin.Get(func(w *widget) []string { return w.Tags })).HideFromIndex(),
			admin.KeyValue("meta", admin.GetNull(func(w *widget) *[]byte {
				if w.Meta == nil {
					return nil
				}
				return &w.Meta
			})).Nullable().HideFromIndex(),
			admin.Textarea("notes", admin.Get(func(w *widget) string { return w.Notes })).HideFromIndex(),
			admin.Text("secret", admin.Get(func(w *widget) string { return w.Secret })).Can("widget:see-secret").HideFromIndex(),
			admin.Number("version", admin.Get(func(w *widget) int { return w.Version })).ReadOnly(),
		)
}

// world is a panel with orders and widgets and a role per test need.
type world struct {
	t      *testing.T
	panel  *admin.Panel
	store  *store
	orders *orderRepo
	refund []string
	c      *admintest.Client
	rec    *audit.MemoryRecorder
}

var roles = []rbac.Role{
	{Name: "admin", Permissions: []rbac.Permission{"*"}},
	{Name: "ops", Permissions: []rbac.Permission{"admin:access", "order:list", "order:view", "order:refund", "widget:list", "widget:view", "widget:create", "widget:update", "widget:delete"}},
	{Name: "viewer", Permissions: []rbac.Permission{"admin:access", "order:list", "order:view", "widget:list", "widget:view"}},
	{Name: "outsider", Permissions: []rbac.Permission{"order:list"}},
	{Name: "stockist", Permissions: []rbac.Permission{"admin:access", "widget:list", "widget:view"}},
}

var subjects = map[string]rbac.Subject{
	"ada":   {Roles: []string{"admin"}, Attrs: map[string]any{"name": "Ada Lovelace"}},
	"otto":  {Roles: []string{"ops"}},
	"vera":  {Roles: []string{"viewer"}},
	"oscar": {Roles: []string{"outsider"}},
	"pia":   {Roles: []string{"ops"}, Attrs: map[string]any{"partner": "north"}},
	"nina":  {Roles: []string{"stockist"}},
}

const csrfSecret = "0123456789abcdef0123456789abcdef"

func newWorld(t *testing.T, opts ...admin.PanelOption) *world {
	t.Helper()
	return newWorldWith(t, nil, opts...)
}

// newWorldWith is newWorld with the registrations of regs instead of the
// orders and widgets resources.
func newWorldWith(t *testing.T, regs func(*orderRepo, *store) []admin.Registrable, opts ...admin.PanelOption) *world {
	t.Helper()
	pol, err := rbac.NewPolicy(roles...)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, store: &store{widgets: map[int64]widget{}}, rec: &audit.MemoryRecorder{}}
	w.orders = &orderRepo{}
	base := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	for i := range 23 {
		partner := "north"
		if i%2 == 1 {
			partner = "south"
		}
		w.orders.rows = append(w.orders.rows, order{
			ID: "ord_" + strconv.Itoa(100+i), Number: strconv.Itoa(10400 + i), Status: []string{"paid", "shipped", "refunded"}[i%3],
			Buyer: "buyer" + strconv.Itoa(i) + "@example.com", Partner: partner,
			TotalCents: int64(1000 + i*137), MarginCents: 987654321 + int64(i), Lines: 1 + i%4, PlacedAt: base.Add(time.Duration(i) * time.Hour),
		})
	}
	w.store.widgets[1] = widget{ID: 1, Name: "Anchor", SKU: "ANC-1", PriceCents: 1250, Kind: "bolt", Variant: "m4", Secret: "s3cr3t-sentinel", Tags: []string{"steel"}}
	w.store.nextID = 1
	defaults := []admin.PanelOption{
		admin.WithBrand(admin.Brand{Name: "Meridian"}),
		admin.WithAuth(admintest.Auth()),
		admin.WithSubject(admintest.Subjects(subjects)),
		admin.WithSubjectTTL(0),
		admin.WithPolicy(pol),
		admin.WithLoginURL("/login"),
		admin.WithCSRFSecret([]byte(csrfSecret)),
		admin.WithTx(w.store.runTx),
		admin.WithTxAudit(func(tx any) audit.Recorder { return tx.(*memTx) }),
		admin.WithAudit(w.rec),
		admin.WithNav(admin.Group("Commerce", "shopping-cart"), admin.Group("Catalog", "package")),
	}
	w.panel = admin.New("admin", append(defaults, opts...)...)
	items := []admin.Registrable{orderResource(w.orders, &w.refund), widgetResource(w.store)}
	if regs != nil {
		items = regs(w.orders, w.store)
	}
	if err := w.panel.Register(items...); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, rt := range w.panel.Routes() {
		mux.Handle(rt.Prefix, rt.Handler)
	}
	w.c = admintest.New(t, mux)
	return w
}

func (w *world) widget(id int64) widget {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	return w.store.widgets[id]
}
