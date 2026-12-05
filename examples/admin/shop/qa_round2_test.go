package shop_test

import (
	"strings"
	"testing"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/quiver"
)

func TestFailedFallbackEnqueueLeavesNoRefund(t *testing.T) {
	opts := func() p2opts {
		q := &txQueue{Queue: quiver.New(quiver.NewMemoryDriver()), fail: true}
		return p2opts{panel: []admin.PanelOption{admin.WithQueue(q)}}
	}
	p2backendsWith(t, opts, func(t *testing.T, e *p2env) {
		t.Helper()

		l := e.c.As("max").Live("/admin/orders/ord_100")
		run := openAction(t, l, map[string]any{"key": "refund"})
		f := runAction(l, run, map[string]any{"amount": "4.00", "reason": "Damaged"})
		if !strings.Contains(f.Raw, "Could not queue") {
			t.Fatalf("the dialog did not say the action was not queued: %s", f.Raw)
		}
		state := e.scalar(`SELECT state FROM admin_runs WHERE id = ?`, run)
		refunds := e.scalar(`SELECT count(*) FROM refunds`)
		order := e.scalar(`SELECT refunded_cents || '|' || status FROM orders WHERE id = 'ord_100'`)
		if state != "failed" || refunds != "0" || order != "0|paid" {
			t.Fatalf("run=%s refunds=%s order=%s; want a failed run and the order untouched", state, refunds, order)
		}
		if e.audits("admin.order.refund", "success") != 0 {
			t.Fatal("the unqueued refund was audited as a success")
		}
	})
}

func TestRelationEditRefusedOnceTheChildLeavesTheParent(t *testing.T) {
	p2backends(t, func(t *testing.T, e *p2env) {
		t.Helper()

		lot := e.scalar(`SELECT id FROM coa_lots WHERE lot = 'ANC-2612'`)
		lab := e.scalar(`SELECT lab FROM coa_lots WHERE id = ?`, lot)
		l := e.c.As("max").Live("/admin/products/1?tab=coa_lots")
		if f := l.Push("rel.edit", map[string]any{"id": lot}); !strings.Contains(f.Raw, "Edit CoA lot") {
			t.Fatalf("rel.edit opened no form: %s", f.Raw)
		}
		e.exec(`UPDATE coa_lots SET product_id = 3 WHERE id = ?`, lot)
		l.Push("form.save", map[string]any{"lot": "ANC-2612", "lab": "Intertek"})
		if got := e.scalar(`SELECT product_id || '|' || lab FROM coa_lots WHERE id = ?`, lot); got != "3|"+lab {
			t.Fatalf("lot = %s after a save from the old parent's manager, want it unchanged", got)
		}
		if e.audits("admin.coa_lot.update", "denied") != 1 || e.audits("admin.coa_lot.update", "success") != 0 {
			t.Fatal("the stale edit was not refused and audited as denied")
		}
		if strings.Contains(l.HTML, "Edit CoA lot") {
			t.Fatal("the refused edit left the child form open")
		}
	})
}
