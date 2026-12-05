package shop_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/examples/admin/shop"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/testkit"
)

// node is one app serving the panel: the web node of a test, or a second
// "worker" node sharing its database.
type node struct {
	panel  *admin.Panel
	queue  quiver.Queue
	broker pubsub.Broker
	web    *admintest.Client
}

type p2env struct {
	*env
	node
	store storage.Store
	gw    *shop.MemoryGateway
	drv   quiver.Driver
	opts  []admin.PanelOption
}

type p2opts struct {
	store  storage.Store
	broker pubsub.Broker
	panel  []admin.PanelOption
}

func p2backends(t *testing.T, fn func(t *testing.T, e *p2env)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db := sqlite.Memory(t)
		fn(t, newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{}))
	})
	t.Run("postgres", func(t *testing.T) {
		std := testkit.Postgres(t)
		fn(t, newP2Env(t, nock.Wrap(std, nock.Postgres), std, nock.Postgres, p2opts{}))
	})
}

func newP2Env(t *testing.T, db shopDB, std *sql.DB, d nock.Dialect, o p2opts) *p2env {
	t.Helper()
	ctx := context.Background()
	if err := shop.Migrate(ctx, std, d); err != nil {
		t.Fatal(err)
	}
	if err := shop.Seed(ctx, db); err != nil {
		t.Fatal(err)
	}
	if o.store == nil {
		o.store = storage.Memory()
	}
	if o.broker == nil {
		o.broker = pubsub.Memory()
	}
	e := &p2env{store: o.store, gw: &shop.MemoryGateway{}, drv: quiver.NewMemoryDriver(), opts: o.panel}
	e.node = e.newNode(t, db, std, d, o.broker)
	e.env = &env{t: t, db: db, sql: std, d: d, c: e.node.web}
	return e
}

// newNode mounts a panel on a new app over the same database, storage, and
// job driver as e, with broker as its pub/sub.
func (e *p2env) newNode(t *testing.T, db shopDB, std *sql.DB, d nock.Dialect, broker pubsub.Broker) node {
	t.Helper()
	q := quiver.New(e.drv)
	shop.RegisterJobs(q, db, e.gw)
	panel, err := shop.NewPanel(std, d, append([]admin.PanelOption{
		admin.WithSubject(admintest.Subjects(subjects)),
		admin.WithSubjectTTL(0),
		admin.WithUploadKey([]byte("shop-upload-signing-key-0123456789abcdef")),
	}, e.opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	csrf, err := fletch.CSRF([]byte(csrfSecret))
	if err != nil {
		t.Fatal(err)
	}
	img := images.New(images.WithSignedTransforms([]byte(imagesKey)),
		images.WithVariants(images.MemoryVariants()), images.WithSource(images.KindStored, e.store), images.WithAuthorizer(admin.ImageAuthorizer(nil)))
	app := fletch.New(fletch.WithNock(db), fletch.WithAuth(admintest.Auth()), fletch.WithQuiver(q),
		fletch.WithPubSub(broker), fletch.WithStorage(e.store), fletch.WithImages(img))
	app.Use(csrf)
	if err := fletch.MountAdmin(app, panel); err != nil {
		t.Fatal(err)
	}
	return node{panel: panel, queue: q, broker: broker, web: admintest.New(t, app.Handler())}
}

func (e *p2env) runDue(q quiver.Queue) int {
	e.t.Helper()
	n, err := q.RunDue(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

const imagesKey = "shop-images-key-0123456789abcdef"

var runRE = regexp.MustCompile(`\b[0-9a-f]{24}\b`)

// openAction opens an action dialog and returns its run ID.
func openAction(t *testing.T, l *admintest.Live, payload map[string]any) string {
	t.Helper()
	before := map[string]bool{}
	for _, f := range l.Frames {
		for _, m := range runRE.FindAllString(f, -1) {
			before[m] = true
		}
	}
	f := l.Push("action.open", payload)
	if f.Err != nil {
		t.Fatalf("action.open %v: %v", payload, f.Err)
	}
	for _, m := range runRE.FindAllString(f.Raw, -1) {
		if !before[m] {
			return m
		}
	}
	t.Fatalf("action.open %v rendered no dialog: %s", payload, f.Raw)
	return ""
}

func runAction(l *admintest.Live, run string, values map[string]any) admintest.Frame {
	return l.Push("action.run", map[string]any{"run": run, "values": values})
}

func toastText(t *testing.T, l *admintest.Live) string {
	t.Helper()
	raw, ok := l.AwaitEvent("admin:toast", 5*time.Second)
	if !ok {
		t.Fatal("no toast arrived")
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	return m["msg"]
}

func TestRefundActionQueuesGatewayJob(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		max := e.c.As("max")
		l := max.Live("/admin/orders/ord_100")
		run := openAction(t, l, map[string]any{"key": "refund"})

		f := runAction(l, run, map[string]any{"amount": "4.00", "reason": "Damaged in transit"})
		if f.Err != nil {
			t.Fatalf("refund: %v", f.Err)
		}
		if got := e.scalar(`SELECT refunded_cents || '|' || status FROM orders WHERE id = 'ord_100'`); got != "400|paid" {
			t.Fatalf("order after refund = %q", got)
		}
		if got := e.scalar(`SELECT amount_cents || '|' || state || '|' || run_id FROM refunds WHERE order_id = 'ord_100'`); got != "400|pending|"+run {
			t.Fatalf("refund row = %q", got)
		}
		if e.audits("admin.order.refund", "success") != 1 {
			t.Fatal("refund was not audited in the transaction")
		}
		meta := e.scalar(`SELECT metadata FROM fletch_audit_log WHERE action = 'admin.order.refund'`)
		if !strings.Contains(meta, run) || !strings.Contains(meta, `"amount"`) {
			t.Errorf("refund audit metadata %s lacks the run or amount", meta)
		}
		if got := e.scalar(`SELECT state FROM admin_runs WHERE id = ?`, run); got != "queued" {
			t.Fatalf("run state before the worker = %q", got)
		}

		runAction(l, run, map[string]any{"amount": "4.00", "reason": "Damaged in transit"})
		if e.scalar(`SELECT count(*) FROM refunds`) != "1" || e.audits("admin.order.refund", "success") != 1 {
			t.Fatal("a double submit ran the refund twice")
		}

		if n := e.runDue(e.queue); n != 1 {
			t.Fatalf("worker ran %d jobs, want 1", n)
		}
		if cents, n := e.gw.Refunded(); cents != 400 || n != 1 {
			t.Fatalf("gateway refunded %d cents in %d calls", cents, n)
		}
		if got := e.scalar(`SELECT state FROM refunds WHERE run_id = ?`, run); got != "settled" {
			t.Fatalf("refund state after the job = %q", got)
		}
		if got := e.scalar(`SELECT state || '|' || done || '/' || total FROM admin_runs WHERE id = ?`, run); got != "succeeded|2/2" {
			t.Fatalf("run after the job = %q", got)
		}
		for _, want := range []string{"Refund queued.", "This action already ran.", "Refund finished."} {
			if msg := toastText(t, l); msg != want {
				t.Fatalf("toast = %q, want %q", msg, want)
			}
		}

		run2 := openAction(t, l, map[string]any{"key": "refund"})
		f = runAction(l, run2, map[string]any{"amount": "50.00"})
		if !strings.Contains(f.Raw, "left to refund") {
			t.Fatalf("an over-balance refund was not refused: %s", f.Raw)
		}
		if e.scalar(`SELECT count(*) FROM refunds`) != "1" || e.scalar(`SELECT refunded_cents FROM orders WHERE id = 'ord_100'`) != "400" {
			t.Fatal("an over-balance refund changed the order")
		}
		if e.runDue(e.queue) != 0 {
			t.Fatal("an over-balance refund queued a job")
		}

		cleo := e.c.As("cleo").Live("/admin/orders/ord_100")
		if f := cleo.Push("action.open", map[string]any{"key": "refund"}); strings.Contains(f.Raw, "data-run") {
			t.Fatal("a clerk opened the refund dialog")
		}
	})
}

func TestInventoryAdjustmentRowAndBulk(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		max := e.c.As("max")
		stock := func(id int) string {
			return e.scalar(`SELECT stock FROM products WHERE id = ?`, id)
		}

		l := max.Live("/admin/products/1")
		run := openAction(t, l, map[string]any{"key": "adjust-stock"})
		if f := runAction(l, run, map[string]any{"delta": "-20", "reason": "Cycle count"}); f.Err != nil {
			t.Fatalf("row adjust: %v", f.Err)
		}
		if stock(1) != "100" {
			t.Fatalf("row adjust: stock = %s", stock(1))
		}

		il := max.Live("/admin/products")
		il.Push("index.select", map[string]any{"id": "1", "on": true})
		il.Push("index.select", map[string]any{"id": "3", "on": true})
		run = openAction(t, il, map[string]any{"key": "adjust-stock"})
		if f := runAction(il, run, map[string]any{"delta": "5", "reason": "Restock"}); f.Err != nil {
			t.Fatalf("bulk adjust: %v", f.Err)
		}
		if stock(1) != "105" || stock(3) != "9" {
			t.Fatalf("bulk adjust: stock = %s, %s", stock(1), stock(3))
		}
		if e.audits("admin.product.adjust-stock", "success") != 2 {
			t.Fatal("adjustments were not audited")
		}
		meta := e.scalar(`SELECT metadata FROM fletch_audit_log WHERE action = 'admin.product.adjust-stock' ORDER BY id DESC LIMIT 1`)
		if !regexp.MustCompile(`"count":\s*2\b`).MatchString(meta) || !strings.Contains(meta, "Restock") {
			t.Errorf("bulk audit metadata = %s", meta)
		}

		il.Push("index.select", map[string]any{"id": "1", "on": true})
		il.Push("index.select", map[string]any{"id": "3", "on": true})
		run = openAction(t, il, map[string]any{"key": "adjust-stock"})
		f := runAction(il, run, map[string]any{"delta": "-50", "reason": "Shrinkage"})
		if !strings.Contains(f.Raw, "below zero") {
			t.Fatalf("the CHECK violation was not shown: %s", f.Raw)
		}
		if stock(1) != "105" || stock(3) != "9" {
			t.Fatalf("the failed bulk run was not rolled back: %s, %s", stock(1), stock(3))
		}
		if e.audits("admin.product.adjust-stock", "success") != 2 {
			t.Fatal("the rolled back run left a success audit")
		}
		if got := e.scalar(`SELECT state FROM admin_runs WHERE id = ?`, run); got != "failed" {
			t.Fatalf("rolled back run state = %q", got)
		}
	})
}

func TestRelationManagers(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		max := e.c.As("max")

		body := max.Get("/admin/orders/ord_100?tab=lines").Body
		if !strings.Contains(body, "Lines") || !strings.Contains(body, "Anchor bolt") || !strings.Contains(body, "$10.00") {
			t.Error("the order's lines tab does not list its line")
		}
		wantStatus(t, e.c.As("nora").Get("/admin/orders/ord_101?tab=lines"), http.StatusNotFound)

		body = max.Get("/admin/products/1?tab=coa_lots").Body
		if !strings.Contains(body, "ANC-2611") || !strings.Contains(body, "ANC-2612") || strings.Contains(body, "TQW-2610") {
			t.Error("the CoA lots tab lists the wrong lots")
		}
		create := "/admin/coa_lots/new?parent=" + url.QueryEscape("products.coa_lots.1")
		if !strings.Contains(body, strings.ReplaceAll(create, "&", "&amp;")) {
			t.Errorf("the CoA lots tab has no create link to %s", create)
		}
		fl := max.Live(create)
		f := fl.Push("form.save", map[string]any{"lot": "ANC-2701", "lab": "SGS"})
		if f.Redirect != "/admin/products/1?tab=coa_lots" {
			t.Fatalf("create from the relation: %+v", f)
		}
		if got := e.scalar(`SELECT product_id || '|' || status FROM coa_lots WHERE lot = 'ANC-2701'`); got != "1|draft" {
			t.Fatalf("created lot = %q", got)
		}
		if e.audits("admin.coa_lot.create", "success") != 1 {
			t.Fatal("lot create was not audited")
		}

		l := max.Live("/admin/products/1?tab=coa_lots")
		lot := e.scalar(`SELECT id FROM coa_lots WHERE lot = 'ANC-2612'`)
		run := openAction(t, l, map[string]any{"key": "publish", "res": "coa_lots", "row": lot})
		if f := runAction(l, run, nil); f.Err != nil {
			t.Fatalf("publish: %v", f.Err)
		}
		if got := e.scalar(`SELECT status FROM coa_lots WHERE id = ?`, lot); got != "published" {
			t.Fatalf("lot status = %q", got)
		}
		if e.audits("admin.coa_lot.publish", "success") != 1 {
			t.Fatal("publish was not audited")
		}

		l = max.Live("/admin/products/3")
		l.Push("rel.tab", map[string]any{"key": "categories"})
		if f := l.Push("rel.find", map[string]any{"q": "supp"}); !strings.Contains(f.Raw, "Supplies") {
			t.Fatalf("the attach search did not find Supplies: %s", f.Raw)
		}
		l.Push("rel.attach", map[string]any{"id": "supplies"})
		if e.scalar(`SELECT count(*) FROM product_categories WHERE product_id = 3 AND category = 'supplies'`) != "1" {
			t.Fatal("attach did not link the category")
		}
		l.Push("rel.detach", map[string]any{"id": "tools"})
		if e.scalar(`SELECT count(*) FROM product_categories WHERE product_id = 3`) != "1" {
			t.Fatal("detach did not unlink the category")
		}
		if e.audits("admin.product.attach", "success") != 1 || e.audits("admin.product.detach", "success") != 1 {
			t.Fatal("attach and detach were not audited")
		}
		l.Push("rel.attach", map[string]any{"id": "no-such"})
		if e.scalar(`SELECT count(*) FROM product_categories WHERE product_id = 3`) != "1" || e.audits("admin.product.attach", "denied") != 1 {
			t.Fatal("attaching a missing category was not refused and audited")
		}
	})
}

type uploadStart struct {
	Token, Method, URL string
}

func beginUpload(t *testing.T, l *admintest.Live, field, typ string, size int) uploadStart {
	t.Helper()
	f := l.Push("upload.begin", map[string]any{"field": field, "type": typ, "size": size})
	raw, ok := f.Events["admin:upload"]
	if !ok {
		t.Fatalf("upload.begin gave no upload: %s", f.Raw)
	}
	var st uploadStart
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	return st
}

// signer is a storage.Memory with a fake presigned upload: the browser
// would PUT to its URL; the test writes the object the way the bucket would.
type signer struct {
	storage.Store
	mu   sync.Mutex
	keys []string
}

func (s *signer) PresignPut(_ context.Context, key string, opts storage.UploadSignOptions) (storage.PresignedUpload, error) {
	s.mu.Lock()
	s.keys = append(s.keys, key)
	s.mu.Unlock()
	return storage.PresignedUpload{URL: "https://bucket.example.test/" + key + "?sig=fake", Method: http.MethodPut, Headers: map[string]string{"Content-Type": opts.ContentType}}, nil
}

func (s *signer) PresignPost(context.Context, string, storage.UploadSignOptions) (storage.PresignedPost, error) {
	return storage.PresignedPost{}, storage.ErrUnsupported
}

func (s *signer) last() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys[len(s.keys)-1]
}

func TestUploadsDirect(t *testing.T) {
	db := sqlite.Memory(t)
	e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{})
	ctx := context.Background()
	max := e.c.As("max")
	png := []byte(tinyPNG(t))

	l := max.Live("/admin/products/1/edit")
	st := beginUpload(t, l, "image", "image/png", len(png))
	if !strings.HasPrefix(st.URL, "/admin/_upload/") || st.Method != http.MethodPut {
		t.Fatalf("direct upload target = %+v", st)
	}
	if strings.Contains(st.URL, "products/") {
		t.Fatal("the upload URL leaks the storage key")
	}
	wantStatus(t, e.c.As("olive").Live("/admin/products").Put(st.URL, "image/png", png), http.StatusForbidden)
	wantStatus(t, l.Put(st.URL, "image/png", png), http.StatusNoContent)
	wantStatus(t, l.Put(st.URL, "image/png", png), http.StatusConflict)
	if f := l.Push("upload.done", map[string]any{"field": "image", "token": st.Token}); f.Err != nil {
		t.Fatalf("upload.done: %v", f.Err)
	}
	f := l.Push("form.save", map[string]any{"name": "Anchor bolt", "sku": "ANC-1", "status": "active", "category": "fasteners", "price_cents": "12.50", "stock": "120", "active": "true", "tags": []string{"steel"}})
	if f.Redirect == "" {
		t.Fatalf("save with an image: %+v", f)
	}
	key := e.scalar(`SELECT image FROM products WHERE id = 1`)
	if !strings.HasPrefix(key, "products/") || !strings.HasSuffix(key, ".png") {
		t.Fatalf("image key = %q", key)
	}
	if rc, err := e.store.Open(ctx, key); err != nil {
		t.Fatalf("stored image: %v", err)
	} else {
		b, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.Equal(b, png) {
			t.Fatal("stored image differs from the upload")
		}
	}
	if res := max.Get("/admin/products/1/files/image"); res.Status != http.StatusOK || res.Body != string(png) {
		t.Fatalf("file download: %d", res.Status)
	}
	if !strings.Contains(max.Get("/admin/products/1").Body, `src="/admin/products/1/files/image?thumb=1"`) {
		t.Error("detail shows no image thumbnail")
	}
	thumb := max.Get("/admin/products/1/files/image?thumb=1")
	if thumb.Status != http.StatusOK || !strings.HasPrefix(thumb.Header.Get("Content-Type"), "image/") || thumb.Body == string(png) {
		t.Errorf("thumbnail: %d %s, rendered %v", thumb.Status, thumb.Header.Get("Content-Type"), thumb.Body != string(png))
	}
	wantStatus(t, e.c.As("cass").Get("/admin/products/1/files/image?thumb=1"), http.StatusForbidden)
	signed, err := images.New(images.WithSignedTransforms([]byte(imagesKey))).URL(ctx, images.Stored(key), images.Op{Width: 160, Height: 160, Fit: images.Cover})
	if err != nil {
		t.Fatal(err)
	}
	if res := max.Get(signed); res.Status != http.StatusForbidden {
		t.Errorf("the image service served a stored upload without the panel's grant: %d", res.Status)
	}

	t.Run("forged key", func(t *testing.T) {
		l := max.Live("/admin/products/2/edit")
		f := l.Push("form.save", map[string]any{"name": "Hex nut", "sku": "HEX-6", "status": "active", "category": "fasteners", "image": key})
		if f.Redirect != "" || e.scalar(`SELECT image FROM products WHERE id = 2`) != "" {
			t.Fatal("a save that named a storage key was accepted")
		}
		if n := e.scalar(`SELECT count(*) FROM fletch_audit_log WHERE action = 'admin.product.update' AND outcome = 'denied' AND metadata LIKE '%image%'`); n != "1" {
			t.Fatalf("the forged key was not audited as denied: %s", n)
		}
		ol := e.c.As("olive").Live("/admin/products/2/edit")
		other := beginUpload(t, ol, "image", "image/png", len(png))
		wantStatus(t, ol.Put(other.URL, "image/png", png), http.StatusNoContent)
		if f := l.Push("upload.done", map[string]any{"field": "image", "token": other.Token}); f.Err == nil {
			t.Fatal("max finished olive's upload")
		}
		tampered := other.Token[:len(other.Token)-2] + "AA"
		wantStatus(t, ol.Put("/admin/_upload/"+tampered, "image/png", png), http.StatusForbidden)
	})

	t.Run("sniff mismatch", func(t *testing.T) {
		l := max.Live("/admin/products/2/edit")
		fake := []byte("<svg xmlns='http://www.w3.org/2000/svg'><script>alert(1)</script></svg>")
		st := beginUpload(t, l, "image", "image/png", len(fake))
		wantStatus(t, l.Put(st.URL, "image/png", fake), http.StatusUnsupportedMediaType)
		if f := l.Push("upload.begin", map[string]any{"field": "image", "type": "image/svg+xml", "size": 10}); !strings.Contains(f.Raw, "must be one of") {
			t.Fatalf("an SVG upload was not refused: %s", f.Raw)
		}
		if f := l.Push("upload.begin", map[string]any{"field": "image", "type": "image/png", "size": 3 << 20}); !strings.Contains(f.Raw, "at most 2 MB") {
			t.Fatalf("an oversized upload was not refused: %s", f.Raw)
		}
	})

	t.Run("orphan sweep", func(t *testing.T) {
		l := max.Live("/admin/products/3/edit")
		st := beginUpload(t, l, "image", "image/png", len(png))
		wantStatus(t, l.Put(st.URL, "image/png", png), http.StatusNoContent)
		n, err := admin.SweepUploads(ctx, e.panel, 0)
		if err != nil || n < 1 {
			t.Fatalf("sweep: %d, %v", n, err)
		}
		if _, err := e.store.Open(ctx, key); err != nil {
			t.Fatal("the sweep deleted a saved image")
		}
		page, err := e.store.(storage.Lister).List(ctx, "products/", storage.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if left := len(page.Objects); left != 1 {
			t.Fatalf("%d objects left under products/, want only the saved image", left)
		}
	})

	if src := admin.CSPSources(e.panel); len(src) != 0 {
		t.Errorf("same-origin uploads and images need no CSP sources, got %v", src)
	}
}

func TestUploadsPresigned(t *testing.T) {
	db := sqlite.Memory(t)
	s := &signer{Store: storage.Memory()}
	e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{store: s})
	ctx := context.Background()
	max := e.c.As("max")
	pdf := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n")

	l := max.Live("/admin/products/1/edit")
	st := beginUpload(t, l, "datasheet", "application/pdf", len(pdf))
	if !strings.HasPrefix(st.URL, "https://bucket.example.test/datasheets/") {
		t.Fatalf("presigned target = %+v", st)
	}
	if _, err := storage.PutWithOptions(ctx, s, s.last(), bytes.NewReader(pdf), storage.PutOptions{ContentType: "application/pdf"}); err != nil {
		t.Fatal(err)
	}
	if f := l.Push("upload.done", map[string]any{"field": "datasheet", "token": st.Token}); f.Err != nil {
		t.Fatalf("upload.done: %v", f.Err)
	}
	f := l.Push("form.save", map[string]any{"name": "Anchor bolt", "sku": "ANC-1", "status": "active", "category": "fasteners", "price_cents": "12.50", "stock": "120", "active": "true", "tags": []string{"steel"}})
	if f.Redirect == "" {
		t.Fatalf("save with a datasheet: %+v", f)
	}
	if got := e.scalar(`SELECT datasheet FROM products WHERE id = 1`); got != s.last() {
		t.Fatalf("datasheet = %q, want %q", got, s.last())
	}

	st = beginUpload(t, l, "datasheet", "application/pdf", 40)
	bad := s.last()
	if _, err := storage.PutWithOptions(ctx, s, bad, strings.NewReader("MZ\x90\x00 this is an executable, not a PDF"), storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if f := l.Push("upload.done", map[string]any{"field": "datasheet", "token": st.Token}); !strings.Contains(f.Raw, "do not match") {
		t.Fatalf("a mismatched presigned upload was accepted: %s", f.Raw)
	}
	if _, err := s.Open(ctx, bad); err == nil {
		t.Fatal("the mismatched object was kept")
	}
	if src := admin.CSPSources(e.panel)["connect-src"]; len(src) != 1 || src[0] != "https://bucket.example.test" {
		t.Errorf("CSPSources connect-src = %v", src)
	}
}

func readCSV(t *testing.T, body string) [][]string {
	t.Helper()
	recs, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatalf("export is not CSV: %v\n%s", err, body)
	}
	return recs
}

func TestCSVExport(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		e.exec(`UPDATE products SET name = ? WHERE id = 2`, `=HYPERLINK("http://evil.test","Hex nut")`)
		e.exec(`UPDATE products SET sku = ? WHERE id = 3`, "@SUM(A1)")

		res := e.c.As("max").Get("/admin/products/export.csv?sort=name")
		wantStatus(t, res, http.StatusOK)
		if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/csv") || !strings.Contains(res.Header.Get("Content-Disposition"), "products.csv") {
			t.Errorf("export headers: %v", res.Header)
		}
		recs := readCSV(t, res.Body)
		head := strings.Join(recs[0], "|")
		for _, banned := range []string{"Vendor", "Cost"} {
			if strings.Contains(head, banned) {
				t.Errorf("export header %q has %s", head, banned)
			}
		}
		if len(recs) != 5 {
			t.Fatalf("export has %d rows, want 4 and a header", len(recs)-1)
		}
		var cells []string
		for _, r := range recs[1:] {
			cells = append(cells, r...)
		}
		joined := strings.Join(cells, "\n")
		if !strings.Contains(joined, `'=HYPERLINK("http://evil.test","Hex nut")`) || !strings.Contains(joined, "'@SUM(A1)") {
			t.Fatalf("formula cells were not neutralized:\n%s", res.Body)
		}
		for _, c := range cells {
			if c != "" && strings.ContainsRune("=+-@\t\r", rune(c[0])) {
				t.Errorf("cell %q starts with a formula character", c)
			}
		}
		if e.audits("admin.product.export", "success") != 1 {
			t.Fatal("the export was not audited")
		}

		if head := readCSV(t, e.c.As("olive").Get("/admin/products/export.csv").Body)[0]; !strings.Contains(strings.Join(head, "|"), "Vendor") {
			t.Errorf("owner export header %v lacks Vendor", head)
		}
		orders := readCSV(t, e.c.As("olive").Get("/admin/orders/export.csv?f.status=refunded").Body)
		if strings.Contains(strings.Join(orders[0], "|"), "Margin") {
			t.Error("the Sensitive margin column was exported")
		}
		if want := e.scalar(`SELECT count(*) FROM orders WHERE status = 'refunded'`); len(orders)-1 != atoi(want) {
			t.Errorf("filtered order export has %d rows, want %s", len(orders)-1, want)
		}

		wantStatus(t, e.c.As("cleo").Get("/admin/products/export.csv"), http.StatusForbidden)
		if e.audits("admin.product.export", "denied") != 1 {
			t.Error("the refused export was not audited")
		}
	})
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n
}

func TestRunProgressAcrossNodes(t *testing.T) {
	t.Run("one node", func(t *testing.T) {
		db := sqlite.Memory(t)
		e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{})
		l := e.c.As("max").Live("/admin/orders/ord_102")
		run := openAction(t, l, map[string]any{"key": "refund"})
		runAction(l, run, map[string]any{"amount": "1.00"})
		e.runDue(e.queue)
		if msg := toastText(t, l); msg != "Refund queued." {
			t.Fatalf("first toast = %q", msg)
		}
		if msg := toastText(t, l); msg != "Refund finished." {
			t.Fatalf("finish toast = %q", msg)
		}
	})

	t.Run("two nodes sharing a broker", func(t *testing.T) {
		db := sqlite.Memory(t)
		e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{})
		worker := e.newNode(t, db, db.StdDB(), nock.SQLite, e.broker)
		worker.web.As("max").Get("/admin")
		l := e.c.As("max").Live("/admin/orders/ord_102")
		run := openAction(t, l, map[string]any{"key": "refund"})
		runAction(l, run, map[string]any{"amount": "1.00"})
		toastText(t, l)
		if n := e.runDue(worker.queue); n != 1 {
			t.Fatalf("the worker ran %d jobs", n)
		}
		if msg := toastText(t, l); msg != "Refund finished." {
			t.Fatalf("finish toast from the worker = %q", msg)
		}
	})

	t.Run("polling fallback", func(t *testing.T) {
		db := sqlite.Memory(t)
		e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{})
		worker := e.newNode(t, db, db.StdDB(), nock.SQLite, pubsub.Memory())
		worker.web.As("max").Get("/admin")
		l := e.c.As("max").Live("/admin/orders/ord_102")
		run := openAction(t, l, map[string]any{"key": "refund"})
		runAction(l, run, map[string]any{"amount": "1.00"})
		toastText(t, l)
		e.runDue(worker.queue)
		if _, ok := l.AwaitEvent("admin:toast", 300*time.Millisecond); ok {
			t.Fatal("a toast crossed brokers that do not share messages")
		}
		f := l.Push("runs.poll", map[string]any{})
		if !strings.Contains(f.Raw, "Refund finished.") {
			t.Fatalf("polling did not finish the run: %s", f.Raw)
		}
	})
}

func TestIndexURLStateRoundTrip(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		max := e.c.As("max")
		l := max.Live("/admin/orders")
		l.Push("index.filter", map[string]any{"key": "status", "value": "paid,shipped"})
		l.Push("index.sort", map[string]any{"key": "total"})
		f := l.Push("index.page", map[string]any{"page": 2})
		var ev struct{ URL string }
		if err := json.Unmarshal(f.Events["admin:url"], &ev); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		u, err := url.Parse(ev.URL)
		if err != nil || u.Query().Get("f.status") != "paid,shipped" || u.Query().Get("sort") != "total" || u.Query().Get("page") != "2" {
			t.Fatalf("URL state = %q", ev.URL)
		}

		want := map[string]bool{}
		rows, err := e.sql.Query(e.q(`SELECT number FROM orders WHERE status IN ('paid', 'shipped') ORDER BY total_cents, id LIMIT 10 OFFSET 10`))
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var n string
			_ = rows.Scan(&n)
			want[n] = true
		}
		rows.Close()
		body := max.Get(ev.URL).Body
		re := regexp.MustCompile(`>104(\d\d)<`)
		got := map[string]bool{}
		for _, m := range re.FindAllStringSubmatch(body, -1) {
			got["104"+m[1]] = true
		}
		if len(want) == 0 || len(got) != len(want) {
			t.Fatalf("reloaded page shows %v, want %v", got, want)
		}
		for n := range want {
			if !got[n] {
				t.Errorf("reloaded page lacks order %s", n)
			}
		}

		f = l.Push("index.lens", map[string]any{"key": "refunded"})
		if err := json.Unmarshal(f.Events["admin:url"], &ev); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if !strings.Contains(ev.URL, "lens=refunded") {
			t.Fatalf("lens URL = %q", ev.URL)
		}
		body = max.Get(ev.URL).Body
		if strings.Contains(body, ">10400<") || !strings.Contains(body, ">10402<") {
			t.Error("the reloaded lens shows orders outside it")
		}

		pl := max.Live("/admin/products?lens=low-stock")
		if strings.Contains(pl.HTML, "Hex nut") || !strings.Contains(pl.HTML, "Torque wrench") {
			t.Error("the low-stock lens did not apply on load")
		}
		pl.Push("index.columns", map[string]any{"cols": []string{"name", "stock"}})
		pl.Push("index.saveView", map[string]any{"name": "Low stock names"})
		if e.scalar(`SELECT count(*) FROM admin_saved_views WHERE subject = 'max'`) != "1" ||
			e.scalar(`SELECT columns FROM admin_column_prefs WHERE subject = 'max'`) != `["name","stock"]` {
			t.Fatal("the view and column choice were not stored")
		}
		body = max.Get("/admin/products").Body
		head := body[strings.Index(body, "<thead"):strings.Index(body, "</thead>")]
		if !strings.Contains(body, "Low stock names") || strings.Contains(head, "SKU") || !strings.Contains(head, "Stock") {
			t.Error("the saved view and column choice did not survive a reload")
		}
		if strings.Contains(e.c.As("olive").Get("/admin/products").Body, "Low stock names") {
			t.Error("another user sees a private saved view")
		}
		pf := max.Get("/admin/products?f.status=draft&f.stock=1..10").Body
		if !strings.Contains(pf, "Torque wrench") || strings.Contains(pf, "Anchor bolt") {
			t.Error("filters from the URL did not apply")
		}
	})
}
