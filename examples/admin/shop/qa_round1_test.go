package shop_test

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/examples/admin/shop"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/s3"
	"github.com/fletchhq/fletch/testkit"
)

func p2backendsWith(t *testing.T, o func() p2opts, fn func(t *testing.T, e *p2env)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db := sqlite.Memory(t)
		fn(t, newP2Env(t, db, db.StdDB(), nock.SQLite, o()))
	})
	t.Run("postgres", func(t *testing.T) {
		std := testkit.Postgres(t)
		fn(t, newP2Env(t, nock.Wrap(std, nock.Postgres), std, nock.Postgres, o()))
	})
}

func TestSelectAllMatchingFollowsNoFilterChange(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		l := e.c.As("max").Live("/admin/products")
		l.Push("index.filter", map[string]any{"key": "status", "value": "active"})
		l.Push("index.selectAll", map[string]any{})
		if f := l.Push("action.open", map[string]any{"key": "adjust-stock"}); !strings.Contains(f.Raw, "Every product matching") {
			t.Fatalf("select all matching did not reach the dialog: %s", f.Raw)
		}
		l.Push("action.cancel", map[string]any{})

		l.Push("index.filter", map[string]any{"key": "status", "value": "draft"})
		if f := l.Push("action.open", map[string]any{"key": "adjust-stock"}); strings.Contains(f.Raw, "Every product matching") || f.Err == nil {
			t.Fatalf("after the filter changed, select all matching now targets the draft products: %s", f.Raw)
		}
	})
}

func TestConfirmedSelectAllRunsOnTheConfirmedQuery(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		l := e.c.As("max").Live("/admin/products")
		l.Push("index.filter", map[string]any{"key": "status", "value": "active"})
		l.Push("index.selectAll", map[string]any{})
		run := openAction(t, l, map[string]any{"key": "adjust-stock"})
		l.Push("index.filter", map[string]any{"key": "status", "value": "draft"})
		if f := runAction(l, run, map[string]any{"delta": "1", "reason": "Recount"}); f.Err != nil {
			t.Fatalf("run: %v", f.Err)
		}
		got := e.scalar(`SELECT stock FROM products WHERE id = 1`) + "," + e.scalar(`SELECT stock FROM products WHERE id = 2`) + "," + e.scalar(`SELECT stock FROM products WHERE id = 3`)
		if got != "121,9001,4" {
			t.Fatalf("stock of products 1-3 = %s, want the two active ones changed and the draft one not", got)
		}
	})
}

// relPolicy adds a linker who may update products and list categories but
// not view them.
func relPolicy(t *testing.T) []admin.PanelOption {
	t.Helper()
	roles := append(slices.Clone(shop.Roles), rbac.Role{Name: "linker", Permissions: []rbac.Permission{
		"admin:access", "product:list", "product:view", "product:update", "category:list", "coa_lot:list",
	}})
	pol, err := rbac.NewPolicy(roles...)
	if err != nil {
		t.Fatal(err)
	}
	subs := maps.Clone(subjects)
	subs["lena"] = rbac.Subject{Roles: []string{"linker"}}
	return []admin.PanelOption{admin.WithPolicy(pol), admin.WithSubject(admintest.Subjects(subs))}
}

func TestRelationMutationsEnforceScopePermissionAndMembership(t *testing.T) {
	p2backendsWith(t, func() p2opts { return p2opts{panel: relPolicy(t)} }, func(t *testing.T, e *p2env) {
		t.Helper()

		links := func() string {
			return e.scalar(`SELECT count(*) FROM product_categories WHERE product_id = 3 AND category = 'supplies'`) + "," +
				e.scalar(`SELECT count(*) FROM product_categories WHERE product_id = 3 AND category = 'tools'`)
		}

		t.Run("attach and detach need view on the related row", func(t *testing.T) {
			l := e.c.As("lena").Live("/admin/products/3")
			l.Push("rel.tab", map[string]any{"key": "categories"})
			l.Push("rel.attach", map[string]any{"id": "supplies"})
			l.Push("rel.detach", map[string]any{"id": "tools"})
			if got := links(); got != "0,1" {
				t.Fatalf("supplies,tools links = %s; a subject who cannot view categories changed them", got)
			}
			if e.audits("admin.product.attach", "denied") != 1 || e.audits("admin.product.detach", "denied") != 1 {
				t.Fatal("the refused attach and detach were not audited as denied")
			}
			if e.audits("admin.product.attach", "success")+e.audits("admin.product.detach", "success") != 0 {
				t.Fatal("a refused relation change was audited as a success")
			}
		})

		t.Run("related-row action must belong to the parent", func(t *testing.T) {
			l := e.c.As("max").Live("/admin/products/1?tab=coa_lots")
			other := e.scalar(`SELECT id FROM coa_lots WHERE lot = 'TQW-2610'`)
			f := l.Push("action.open", map[string]any{"key": "publish", "res": "coa_lots", "row": other})
			if strings.Contains(f.Raw, "data-run") {
				t.Fatalf("product 1 opened an action on product 3's lot: %s", f.Raw)
			}
			if e.scalar(`SELECT status FROM coa_lots WHERE id = ?`, other) != "draft" || e.audits("admin.coa_lot.publish", "denied") != 1 {
				t.Fatal("the cross-parent action was not refused and audited")
			}

			own := e.scalar(`SELECT id FROM coa_lots WHERE lot = 'ANC-2612'`)
			run := openAction(t, l, map[string]any{"key": "publish", "res": "coa_lots", "row": own})
			e.exec(`UPDATE coa_lots SET product_id = 3 WHERE id = ?`, own)
			runAction(l, run, nil)
			if e.scalar(`SELECT status FROM coa_lots WHERE id = ?`, own) != "draft" || e.audits("admin.coa_lot.publish", "success") != 0 {
				t.Fatal("an action ran on a lot that left the parent after the dialog opened")
			}
			if e.audits("admin.coa_lot.publish", "denied") != 2 {
				t.Fatal("the refused run was not audited as denied")
			}
		})

		t.Run("parent that leaves the subject's scope", func(t *testing.T) {
			l := e.c.As("nora").Live("/admin/products/2?tab=categories")
			e.exec(`UPDATE products SET vendor = 'south' WHERE id = 2`)
			l.Push("rel.attach", map[string]any{"id": "supplies"})
			if e.scalar(`SELECT count(*) FROM product_categories WHERE product_id = 2`) != "1" {
				t.Fatal("attach went through on a parent outside the subject's scope")
			}
		})
	})
}

func TestMixedScopeBulkIsRefusedWhole(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		l := e.c.As("nora").Live("/admin/products")
		l.Push("index.select", map[string]any{"id": "1", "on": true})
		l.Push("index.select", map[string]any{"id": "3", "on": true})
		run := openAction(t, l, map[string]any{"key": "adjust-stock"})
		f := runAction(l, run, map[string]any{"delta": "1", "reason": "Recount"})
		if !strings.Contains(f.Raw, "every selected record") {
			t.Fatalf("a bulk run reaching outside the vendor's scope was not refused: %s", f.Raw)
		}
		if got := e.scalar(`SELECT stock FROM products WHERE id = 1`) + "," + e.scalar(`SELECT stock FROM products WHERE id = 3`); got != "120,4" {
			t.Fatalf("stock after a refused mixed-scope run = %s, want 120,4", got)
		}
		if e.audits("admin.product.adjust-stock", "denied") != 1 || e.audits("admin.product.adjust-stock", "success") != 0 {
			t.Fatal("the refused bulk run was not audited as denied")
		}
		if n := e.scalar(`SELECT count(*) FROM admin_runs WHERE id = ?`, run); n != "0" {
			t.Fatalf("the refused bulk run left %s run records", n)
		}
	})
}

// flakyLedger fails Commit while fail is set.
type flakyLedger struct {
	admin.UploadLedger
	fail *atomic.Bool
}

func (l flakyLedger) Commit(ctx context.Context, key string) error {
	if l.fail.Load() {
		return errors.New("ledger down")
	}
	return l.UploadLedger.Commit(ctx, key)
}

type flakyState struct {
	admin.StateStore
	fail *atomic.Bool
}

func (s flakyState) Uploads() admin.UploadLedger { return flakyLedger{s.StateStore.Uploads(), s.fail} }

var productForm = map[string]any{"name": "Anchor bolt", "sku": "ANC-1", "status": "active", "category": "fasteners", "price_cents": "12.50", "stock": "120", "active": "true", "tags": []string{"steel"}}

// uploadImage uploads png into the image field of the form in l.
func uploadImage(t *testing.T, l *admintest.Live, png []byte) {
	t.Helper()
	st := beginUpload(t, l, "image", "image/png", len(png))
	wantStatus(t, l.Put(st.URL, "image/png", png), 204)
	if f := l.Push("upload.done", map[string]any{"field": "image", "token": st.Token}); f.Err != nil {
		t.Fatalf("upload.done: %v", f.Err)
	}
}

func exists(store storage.Store, key string) bool {
	_, err := store.Stat(context.Background(), key)
	return err == nil
}

func TestUploadLedgerFailureFailsTheSave(t *testing.T) {
	db := sqlite.Memory(t)
	var fail atomic.Bool
	e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{panel: []admin.PanelOption{admin.WithState(flakyState{admin.NockState(db), &fail})}})
	png := []byte(tinyPNG(t))
	max := e.c.As("max")

	l := max.Live("/admin/products/1/edit")
	uploadImage(t, l, png)
	if f := l.Push("form.save", productForm); f.Redirect == "" {
		t.Fatalf("first save: %s", f.Raw)
	}
	first := e.scalar(`SELECT image FROM products WHERE id = 1`)

	fail.Store(true)
	l = max.Live("/admin/products/1/edit")
	uploadImage(t, l, png)
	f := l.Push("form.save", productForm)
	if f.Redirect != "" || !strings.Contains(f.Raw, "Could not save") {
		t.Fatalf("a save whose upload could not be committed went through: %+v", f)
	}
	if got := e.scalar(`SELECT image FROM products WHERE id = 1`); got != first {
		t.Fatalf("image = %q after the failed save, want %q", got, first)
	}
	if !exists(e.store, first) {
		t.Fatal("the failed save deleted the image the record still uses")
	}
	if e.scalar(`SELECT count(*) FROM admin_uploads WHERE committed = ?`, true) != "1" {
		t.Fatal("the failed save left a committed upload behind")
	}
}

func TestSweepBeforeSaveRefusesTheUpload(t *testing.T) {
	db := sqlite.Memory(t)
	e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{})
	ctx := context.Background()
	l := e.c.As("max").Live("/admin/products/1/edit")
	uploadImage(t, l, []byte(tinyPNG(t)))
	if n, err := admin.SweepUploads(ctx, e.panel, 0); err != nil || n != 1 {
		t.Fatalf("sweep: %d, %v", n, err)
	}
	f := l.Push("form.save", productForm)
	if f.Redirect != "" || !strings.Contains(f.Raw, "expired") {
		t.Fatalf("a save of a swept upload went through: %+v", f)
	}
	if got := e.scalar(`SELECT image FROM products WHERE id = 1`); got != "" {
		t.Fatalf("the record points at the swept object %q", got)
	}
	if e.audits("admin.product.update", "success") != 0 {
		t.Fatal("the refused save was audited as a success")
	}
}

func TestSaveRacingSweepNeverLeavesAMissingObject(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		ctx := context.Background()
		png := []byte(tinyPNG(t))
		max := e.c.As("max")
		saved := 0
		for range 8 {
			l := max.Live("/admin/products/1/edit")
			uploadImage(t, l, png)
			var wg sync.WaitGroup
			var sweepErr error
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, sweepErr = admin.SweepUploads(ctx, e.panel, 0)
			}()
			if f := l.Push("form.save", productForm); f.Redirect != "" {
				saved++
			}
			wg.Wait()
			if sweepErr != nil {
				t.Fatal(sweepErr)
			}
			if key := e.scalar(`SELECT image FROM products WHERE id = 1`); key != "" && !exists(e.store, key) {
				t.Fatalf("product 1 points at %s, which the sweep deleted", key)
			}
		}
		t.Logf("%d of 8 saves beat the sweep", saved)
	})
}

// flakyStore fails Delete while fail is set.
type flakyStore struct {
	storage.Store
	fail atomic.Bool
}

func (s *flakyStore) Delete(ctx context.Context, key string) error {
	if s.fail.Load() {
		return errors.New("bucket down")
	}
	return s.Store.Delete(ctx, key)
}

func TestSweepRetriesAFailedDelete(t *testing.T) {
	db := sqlite.Memory(t)
	fs := &flakyStore{Store: storage.Memory()}
	e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{store: fs})
	ctx := context.Background()
	l := e.c.As("max").Live("/admin/products/1/edit")
	uploadImage(t, l, []byte(tinyPNG(t)))
	fs.fail.Store(true)
	if n, err := admin.SweepUploads(ctx, e.panel, 0); err == nil || n != 0 {
		t.Fatalf("sweep with a failing bucket: %d, %v", n, err)
	}
	fs.fail.Store(false)
	if n, err := admin.SweepUploads(ctx, e.panel, 0); err != nil || n != 1 {
		t.Fatalf("the retry sweep deleted %d objects, %v; want the one the first sweep could not", n, err)
	}
	if e.scalar(`SELECT count(*) FROM admin_uploads`) != "0" {
		t.Fatal("the retried sweep left its claim")
	}
}

// txQueue stands in for a queue in front of a real one: in "tx" mode it
// takes jobs inside the panel's transaction, and either mode can fail.
type txQueue struct {
	quiver.Queue
	tx, fail bool
	mu       sync.Mutex
	inTx     int
}

func (q *txQueue) EnqueueRawTx(_ context.Context, _ any, items ...quiver.EnqueueItem) ([]string, error) {
	if !q.tx {
		return nil, quiver.ErrNoTx
	}
	if q.fail {
		return nil, errors.New("queue down")
	}
	q.mu.Lock()
	q.inTx += len(items)
	q.mu.Unlock()
	return []string{"job-1"}, nil
}

func (q *txQueue) EnqueueRaw(ctx context.Context, items ...quiver.EnqueueItem) ([]string, error) {
	if q.fail {
		return nil, errors.New("queue down")
	}
	return q.Queue.EnqueueRaw(ctx, items...)
}

func TestQueuedRunIsAtomicWithItsRecord(t *testing.T) {
	refund := func(t *testing.T, q *txQueue) (*p2env, string, admintest.Frame) {
		t.Helper()

		db := sqlite.Memory(t)
		e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{panel: []admin.PanelOption{admin.WithQueue(q)}})
		l := e.c.As("max").Live("/admin/orders/ord_100")
		run := openAction(t, l, map[string]any{"key": "refund"})
		return e, run, runAction(l, run, map[string]any{"amount": "4.00", "reason": "Damaged"})
	}
	underlying := func() quiver.Queue { return quiver.New(quiver.NewMemoryDriver()) }

	t.Run("transactional queue commits all together", func(t *testing.T) {
		q := &txQueue{Queue: underlying(), tx: true}
		e, run, _ := refund(t, q)
		if q.inTx != 1 || e.scalar(`SELECT state FROM admin_runs WHERE id = ?`, run) != "queued" ||
			e.scalar(`SELECT count(*) FROM refunds`) != "1" || e.audits("admin.order.refund", "success") != 1 {
			t.Fatal("a transactional enqueue did not commit the job, run, refund, and audit")
		}
	})

	t.Run("transactional enqueue failure rolls the run back", func(t *testing.T) {
		q := &txQueue{Queue: underlying(), tx: true, fail: true}
		e, run, f := refund(t, q)
		if n := e.scalar(`SELECT count(*) FROM admin_runs WHERE id = ?`, run); n != "0" {
			t.Fatalf("the failed enqueue left %s run records", n)
		}
		if e.scalar(`SELECT count(*) FROM refunds`) != "0" || e.scalar(`SELECT refunded_cents FROM orders WHERE id = 'ord_100'`) != "0" {
			t.Fatal("the failed enqueue left the refund's writes")
		}
		if e.audits("admin.order.refund", "success") != 0 {
			t.Fatal("the failed enqueue was audited as a success")
		}
		if !strings.Contains(f.Raw, "Could not queue") {
			t.Fatalf("the dialog did not say the action was not queued: %s", f.Raw)
		}
	})

	t.Run("fallback enqueue failure fails the run", func(t *testing.T) {
		q := &txQueue{Queue: underlying(), fail: true}
		e, run, _ := refund(t, q)
		if got := e.scalar(`SELECT state FROM admin_runs WHERE id = ?`, run); got != "failed" {
			t.Fatalf("run state after a failed fallback enqueue = %q, want failed", got)
		}
		if e.audits("admin.order.refund", "success") != 0 {
			t.Fatal("a run whose job was never queued was audited as a success")
		}
	})
}

func TestRealS3PresignAndCSPSources(t *testing.T) {
	db := sqlite.Memory(t)
	bucket := s3.New(s3.Bucket("shop-media"), s3.Endpoint("https://s3.example.test"), s3.Region("us-east-1"),
		s3.Credentials("AKIDSYNTHETIC0000000", "synthetic/secret/key/not/a/real/one0000"), s3.PathStyle(true))
	e := newP2Env(t, db, db.StdDB(), nock.SQLite, p2opts{store: bucket})
	l := e.c.As("max").Live("/admin/products/1/edit")
	st := beginUpload(t, l, "image", "image/png", 1234)
	u, err := url.Parse(st.URL)
	if err != nil || u.Scheme != "https" || u.Host != "s3.example.test" || !strings.HasPrefix(u.Path, "/shop-media/products/") || st.Method != "PUT" {
		t.Fatalf("presigned upload = %+v", st)
	}
	if signed := u.Query().Get("X-Amz-SignedHeaders"); !strings.Contains(signed, "content-length") || !strings.Contains(signed, "content-type") {
		t.Fatalf("the presigned PUT does not pin the size and type: signed headers %q", signed)
	}
	if src := admin.CSPSources(e.panel)["connect-src"]; len(src) != 1 || src[0] != "https://s3.example.test" {
		t.Fatalf("CSPSources connect-src = %v", src)
	}
}

func TestRelationManagerChildFormsAndDeletes(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		max := e.c.As("max")
		own := e.scalar(`SELECT id FROM coa_lots WHERE lot = 'ANC-2612'`)
		other := e.scalar(`SELECT id FROM coa_lots WHERE lot = 'TQW-2610'`)

		t.Run("create in a modal with the parent locked", func(t *testing.T) {
			l := max.Live("/admin/products/1?tab=coa_lots")
			if regexp.MustCompile(`<th[^>]*>Product</th>`).MatchString(l.HTML) {
				t.Error("the CoA lots manager repeats its parent product in every row")
			}
			if f := l.Push("rel.create", map[string]any{}); !strings.Contains(f.Raw, "New CoA lot") {
				t.Fatalf("rel.create opened no child form: %s", f.Raw)
			}
			f := l.Push("form.save", map[string]any{"lot": "ANC-2801", "lab": "SGS", "product_id": "3"})
			if f.Redirect != "" || e.scalar(`SELECT count(*) FROM coa_lots WHERE lot = 'ANC-2801'`) != "0" {
				t.Fatal("a child form accepted a different parent")
			}
			l.Push("rel.close", map[string]any{})
			l.Push("rel.create", map[string]any{})
			f = l.Push("form.save", map[string]any{"lot": "ANC-2801", "lab": "SGS"})
			if f.Redirect != "" || toastText(t, l) != "CoA lot created." {
				t.Fatalf("modal create: %+v", f)
			}
			if got := e.scalar(`SELECT product_id FROM coa_lots WHERE lot = 'ANC-2801'`); got != "1" {
				t.Fatalf("the modal created the lot under product %s", got)
			}
			if e.audits("admin.coa_lot.create", "success") != 1 {
				t.Fatal("the modal create was not audited")
			}
		})

		t.Run("edit and delete only the parent's children", func(t *testing.T) {
			l := max.Live("/admin/products/1?tab=coa_lots")
			if f := l.Push("rel.edit", map[string]any{"id": other}); strings.Contains(f.Raw, "Edit CoA lot") {
				t.Fatal("the manager opened another product's lot for editing")
			}
			if f := l.Push("rel.delete", map[string]any{"id": other}); strings.Contains(f.Raw, "alertdialog") {
				t.Fatal("the manager offered to delete another product's lot")
			}
			if e.audits("admin.coa_lot.update", "denied") != 1 || e.audits("admin.coa_lot.delete", "denied") != 1 {
				t.Fatal("the refused cross-parent edit and delete were not audited")
			}

			if f := l.Push("rel.edit", map[string]any{"id": own}); !strings.Contains(f.Raw, "Edit CoA lot") {
				t.Fatalf("rel.edit opened no form: %s", f.Raw)
			}
			l.Push("form.save", map[string]any{"lot": "ANC-2612", "lab": "Intertek"})
			if e.scalar(`SELECT lab FROM coa_lots WHERE id = ?`, own) != "Intertek" || e.audits("admin.coa_lot.update", "success") != 1 {
				t.Fatal("the modal edit was not saved and audited")
			}

			l.Push("rel.delete", map[string]any{"id": own})
			e.exec(`UPDATE coa_lots SET product_id = 3 WHERE id = ?`, own)
			l.Push("rel.deleteConfirm", map[string]any{})
			if e.scalar(`SELECT count(*) FROM coa_lots WHERE id = ?`, own) != "1" {
				t.Fatal("a confirmed delete removed a lot that left the parent")
			}
			e.exec(`UPDATE coa_lots SET product_id = 1 WHERE id = ?`, own)
			l.Push("rel.delete", map[string]any{"id": own})
			l.Push("rel.deleteConfirm", map[string]any{})
			if e.scalar(`SELECT count(*) FROM coa_lots WHERE id = ?`, own) != "0" || e.audits("admin.coa_lot.delete", "success") != 1 {
				t.Fatal("the confirmed delete did not remove and audit the lot")
			}
		})

		t.Run("a clerk cannot delete", func(t *testing.T) {
			lot := e.scalar(`SELECT id FROM coa_lots WHERE lot = 'ANC-2611'`)
			l := e.c.As("cleo").Live("/admin/products/1?tab=coa_lots")
			if strings.Contains(l.HTML, `x-on:click="deleteRow"`) {
				t.Error("a clerk is offered Delete")
			}
			l.Push("rel.delete", map[string]any{"id": lot})
			l.Push("rel.deleteConfirm", map[string]any{})
			if e.scalar(`SELECT count(*) FROM coa_lots WHERE id = ?`, lot) != "1" {
				t.Fatal("a clerk deleted a lot")
			}
		})

		t.Run("inline managers on the edit view", func(t *testing.T) {
			body := max.Get("/admin/products/1/edit").Body
			if !strings.Contains(body, `data-key="coa_lots"`) || strings.Contains(body, `data-key="categories"`) {
				t.Fatal("the edit view should show the Inline CoA lots manager and only it")
			}
			l := max.Live("/admin/products/1/edit")
			if f := l.Push("rel.create", map[string]any{}); !strings.HasPrefix(f.Redirect, "/admin/coa_lots/new?parent=") {
				t.Fatalf("Add on the edit view: %+v", f)
			}
			lot := e.scalar(`SELECT id FROM coa_lots WHERE lot = 'ANC-2611'`)
			l = max.Live("/admin/products/1/edit")
			if f := l.Push("rel.edit", map[string]any{"id": lot}); f.Redirect != "/admin/coa_lots/"+lot+"/edit" {
				t.Fatalf("Edit on the edit view: %+v", f)
			}
			l = max.Live("/admin/products/1/edit")
			if f := l.Push("form.save", productForm); f.Redirect == "" {
				t.Fatalf("the edit form with a manager no longer saves: %s", f.Raw)
			}
		})
	})
}
