package shop_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/examples/admin/shop"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router/secure"
	"github.com/fletchhq/fletch/storage"
)

// TestPhase2UIInBrowser drives the filter bar, lenses, saved views, bulk
// bar, action dialog, run tray, relation tabs, combobox, and dropzone in
// Chromium under the strict CSP, in light and dark mode and at 390px, and
// fails on any CSP violation, console error, or Alpine warning.
func TestPhase2UIInBrowser(t *testing.T) {
	db := sqlite.Memory(t)
	ctx := context.Background()
	if err := shop.Migrate(ctx, db.StdDB(), nock.SQLite); err != nil {
		t.Fatal(err)
	}
	if err := shop.Seed(ctx, db); err != nil {
		t.Fatal(err)
	}
	q, store := quiver.Memory(), storage.Memory()
	shop.RegisterJobs(q, db, &shop.MemoryGateway{})
	panel, err := shop.NewPanel(db.StdDB(), nock.SQLite, admin.WithSubject(admintest.Subjects(subjects)))
	if err != nil {
		t.Fatal(err)
	}
	csrf, err := fletch.CSRF([]byte(csrfSecret))
	if err != nil {
		t.Fatal(err)
	}
	img := images.New(images.WithSignedTransforms([]byte(imagesKey)),
		images.WithVariants(images.MemoryVariants()), images.WithSource(images.KindStored, store), images.WithAuthorizer(admin.ImageAuthorizer(nil)))
	app := fletch.New(fletch.WithNock(db), fletch.WithAuth(admintest.Auth()), fletch.WithQuiver(q),
		fletch.WithPubSub(pubsub.Memory()), fletch.WithStorage(store), fletch.WithImages(img))
	app.Use(secure.New(admin.StrictCSP()), csrf)
	if err := fletch.MountAdmin(app, panel); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)

	scalar := func(query string) string {
		t.Helper()
		var s string
		if err := db.StdDB().QueryRow(query).Scan(&s); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return s
	}

	p := launchChrome(t)
	p.recordProblems()
	p.call("Network.enable", nil)
	p.call("Network.setExtraHTTPHeaders", map[string]any{"headers": map[string]string{admintest.UserHeader: "olive"}})
	p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false})
	dir := os.Getenv("ADMIN_SCREENS")
	shot := func(name string) {
		if dir != "" {
			p.screenshot(filepath.Join(dir, name+".png"))
		}
	}
	open := func(path string) {
		p.navigate(srv.URL + path)
		p.waitFor("Alpine started", `String(!!(window.Alpine && document.querySelector("[data-admin-panel]")))`, "true")
	}
	click := func(sel string) {
		p.t.Helper()
		if got := p.eval(`(() => { const el = document.querySelector(` + jsq(sel) + `); if (!el) return "missing"; el.click(); return "" })()`); got != "" {
			p.t.Fatalf("click %s: %s", sel, got)
		}
	}
	type_ := func(sel, text string) {
		p.t.Helper()
		if got := p.eval(`(() => { const el = document.querySelector(` + jsq(sel) + `); if (!el) return "missing"; el.focus(); el.value = ` + jsq(text) + `; el.dispatchEvent(new Event("input", {bubbles: true})); return "" })()`); got != "" {
			p.t.Fatalf("type into %s: %s", sel, got)
		}
	}
	toast := func(msg string) {
		p.waitFor("toast "+msg, `String([...document.querySelectorAll(".admin-toast .toast-msg")].some((e) => e.textContent === `+jsq(msg)+`))`, "true")
	}

	for _, mode := range []struct{ scheme, canvas string }{{"light", "rgb(250, 250, 250)"}, {"dark", "rgb(9, 9, 11)"}} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": mode.scheme}}})
		run := func(name string, fn func()) {
			t.Run(mode.scheme+"/"+name, func(t *testing.T) {
				p.t = t
				fn()
				p.waitFor("canvas color", `getComputedStyle(document.body).backgroundColor`, mode.canvas)
				shot(fmt.Sprintf("p2-%s-%s", name, mode.scheme))
				p.noProblems()
			})
		}

		run("filters-lenses-views", func() {
			open("/admin/products")
			click(`.lens[data-key="low-stock"]`)
			p.waitFor("lens in URL", `String(location.search.includes("lens=low-stock"))`, "true")
			click(`.filter-bar > .menu > button`)
			p.waitFor("filter menu", `String(getComputedStyle(document.querySelector(".filter-panel")).display !== "none")`, "true")
			click(`fieldset[data-filter="status"] input[value="draft"]`)
			p.waitFor("filter in URL", `String(location.search.includes("f.status=draft"))`, "true")
			p.waitFor("filtered rows", `String(document.querySelector("tbody").innerText.includes("Torque wrench") && !document.querySelector("tbody").innerText.includes("Anchor bolt"))`, "true")
			p.eval(`(() => { location.reload(); return "" })()`)
			p.waitFor("Alpine started", `String(!!(window.Alpine && document.querySelector("[data-admin-panel]")))`, "true")
			p.waitFor("state survives reload", `String(document.querySelector(".lens.active").getAttribute("data-key") === "low-stock" && !!document.querySelector(".filter-chip") && !document.querySelector("tbody").innerText.includes("Anchor bolt"))`, "true")
			click(`.filter-end .menu:first-child > button`)
			type_(`#admin-view-name`, "Drafts low "+mode.scheme)
			click(`[data-save-view] .btn-primary`)
			toast("View saved.")
			click(`.filter-end .menu:last-child > button`)
			p.waitFor("columns menu", `String(getComputedStyle(document.querySelector(".columns-panel")).display !== "none")`, "true")
			click(`.columns-panel input[value="sku"]`)
			p.waitFor("SKU column hidden", `String(![...document.querySelectorAll("thead th")].some((th) => th.textContent.includes("SKU")))`, "true")
			click(`.columns-panel input[value="sku"]`)
			p.waitFor("SKU column back", `String([...document.querySelectorAll("thead th")].some((th) => th.textContent.includes("SKU")))`, "true")
		})

		run("bulk-action-modal", func() {
			open("/admin/products")
			before := scalar(`SELECT stock FROM products WHERE id = 1`)
			click(`tbody tr:first-child .sel-box`)
			p.waitFor("bulk bar", `String(!!document.querySelector(".bulk-bar .bulk-count"))`, "true")
			click(`.bulk-bar button[data-key="adjust-stock"]`)
			p.waitFor("action modal", `String(!!document.querySelector(".modal [name=delta]"))`, "true")
			shot("p2-modal-" + mode.scheme)
			type_(`.modal [name=delta]`, "1")
			type_(`.modal [name=reason]`, "Browser count")
			click(`.modal button[type=submit]`)
			p.waitFor("modal closed", `String(!document.querySelector(".modal"))`, "true")
			p.waitFor("stock changed", `"`+before+`"`, before)
			if got := scalar(`SELECT stock FROM products WHERE id = 1`); got == before {
				t.Fatalf("the bulk action did not change stock (%s)", got)
			}
		})

		run("relation-tabs-combobox", func() {
			open("/admin/products/3")
			click(`.rel-tab[data-key="categories"]`)
			p.waitFor("categories tab", `document.querySelector(".rel-tab.active").getAttribute("data-key")`, "categories")
			type_(`.combo-input`, "Fast")
			p.waitFor("combobox results", `String([...document.querySelectorAll(".combo-opt")].some((b) => b.textContent.includes("Fasteners")))`, "true")
			p.eval(`(() => { [...document.querySelectorAll(".combo-opt")].find((b) => b.textContent.includes("Fasteners")).click(); return "" })()`)
			toast("Attached.")
			click(`.rel-tab[data-key="coa_lots"]`)
			p.waitFor("lots tab", `document.querySelector(".rel-tab.active").getAttribute("data-key")`, "coa_lots")
			p.waitFor("lot row", `String(document.querySelector("#rel-panel[role=tabpanel]").innerText.includes("TQW-2610"))`, "true")
		})

		run("relation-modal", func() {
			lot := "ANC-27" + map[string]string{"light": "01", "dark": "02"}[mode.scheme]
			open("/admin/products/1?tab=coa_lots")
			click(`.rel-end a.btn`)
			p.waitFor("child form modal", `String(!!document.querySelector(".modal [name=lot]"))`, "true")
			p.waitFor("parent locked", `(() => { const f = document.querySelector('.modal [data-field="product_id"]'); return String(!!f && f.innerText.includes("Anchor bolt") && !f.querySelector("input:not([type=hidden])")) })()`, "true")
			shot("p2-relation-create-" + mode.scheme)
			type_(`.modal [name=lot]`, lot)
			type_(`.modal [name=lab]`, "SGS")
			click(`.modal button[type=submit]`)
			toast("CoA lot created.")
			p.waitFor("modal closed", `String(!document.querySelector(".modal"))`, "true")
			if got := scalar(`SELECT product_id || '|' || lab FROM coa_lots WHERE lot = '` + lot + `'`); got != "1|SGS" {
				t.Fatalf("lot created from the modal = %q", got)
			}
			row := `[...document.querySelectorAll("#rel-panel tbody tr")].find((r) => r.innerText.includes(` + jsq(lot) + `))`
			p.waitFor("new lot listed", `String(!!`+row+`)`, "true")
			item := func(label string) string {
				return `(() => { [...` + row + `.querySelectorAll(".menu-item")].find((b) => b.textContent.trim() === ` + jsq(label) + `).click(); return "" })()`
			}
			p.eval(item("Edit"))
			p.waitFor("edit modal", `String(document.querySelector(".modal [name=lot]")?.value === `+jsq(lot)+`)`, "true")
			type_(`.modal [name=lab]`, "Eurofins")
			click(`.modal button[type=submit]`)
			toast("CoA lot saved.")
			if got := scalar(`SELECT lab FROM coa_lots WHERE lot = '` + lot + `'`); got != "Eurofins" {
				t.Fatalf("lab after the modal edit = %q", got)
			}
			p.waitFor("edit modal closed", `String(!document.querySelector(".modal"))`, "true")
			p.eval(item("Delete"))
			p.waitFor("delete confirmation", `String(!!document.querySelector(".modal[role=alertdialog]"))`, "true")
			click(`.modal .btn-danger`)
			toast("CoA lot deleted.")
			if got := scalar(`SELECT count(*) FROM coa_lots WHERE lot = '` + lot + `'`); got != "0" {
				t.Fatalf("the lot survived its delete: %s", got)
			}
		})

		run("refund-run-tray", func() {
			order := map[string]string{"light": "ord_103", "dark": "ord_104"}[mode.scheme]
			open("/admin/orders/" + order)
			click(`.page-actions button[data-key="refund"]`)
			p.waitFor("refund modal", `String(!!document.querySelector(".modal [name=amount]"))`, "true")
			type_(`.modal [name=amount]`, "1.00")
			click(`.modal button[type=submit]`)
			p.waitFor("run tray", `String(!!document.querySelector(".run-tray .run"))`, "true")
			if _, err := q.RunDue(ctx); err != nil {
				t.Fatal(err)
			}
			p.waitFor("run finished", `String(!!document.querySelector(".run-tray .run.state-succeeded"))`, "true")
			toast("Refund finished.")
		})

		run("dropzone", func() {
			open("/admin/products/2/edit")
			p.eval(`(() => {
				const b = ` + jsq(tinyPNG(t)) + `;
				const bytes = Uint8Array.from(b, (c) => c.charCodeAt(0));
				const dt = new DataTransfer();
				dt.items.add(new File([bytes], "nut.png", {type: "image/png"}));
				const input = document.querySelector('.dropzone[data-field="image"] .dz-input');
				input.files = dt.files;
				input.dispatchEvent(new Event("change", {bubbles: true}));
				return "";
			})()`)
			p.waitFor("upload shown", `String(!!document.querySelector('.dropzone[data-field="image"] .dz-current'))`, "true")
			p.waitFor("preview loaded", `(() => { const i = document.querySelector('.dropzone[data-field="image"] .dz-thumb'); return String(!!i && i.complete && i.naturalWidth > 0) })()`, "true")
			click(`.form-bar button[type="submit"]`)
			p.waitFor("saved", `location.pathname`, "/admin/products/2")
			if !strings.HasPrefix(scalar(`SELECT image FROM products WHERE id = 2`), "products/") {
				t.Fatal("the dropped image was not saved")
			}
			p.waitFor("detail thumbnail", `(() => { const i = document.querySelector('img[src$="/files/image?thumb=1"]'); return String(!!i && i.complete && i.naturalWidth > 0) })()`, "true")
			_, _ = db.StdDB().Exec(`UPDATE products SET image = '' WHERE id = 2`)
		})
	}

	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": false})
	noOverflow := `String(document.documentElement.scrollWidth <= window.innerWidth && document.body.scrollWidth <= window.innerWidth)`
	// crumbsApart compares the boxes of every shown breadcrumb part, in
	// order, and checks each fits inside the bar.
	crumbsApart := `(() => {
		const bar = document.querySelector(".crumbs ol").getBoundingClientRect();
		const parts = [...document.querySelectorAll(".crumbs li")].filter((li) => getComputedStyle(li).display !== "none")
			.flatMap((li) => [...li.children]).map((e) => e.getBoundingClientRect()).filter((r) => r.width > 0);
		if (parts.length === 0) return "no crumbs";
		for (let i = 1; i < parts.length; i++) if (parts[i].left < parts[i - 1].right - 0.5) return "crumb " + i + " overlaps the one before";
		for (const r of parts) if (r.left < bar.left - 0.5 || r.right > bar.right + 0.5) return "a crumb leaves the bar";
		return "apart";
	})()`
	for _, v := range []struct{ name, path, setup string }{
		{"index-filters", "/admin/products?lens=low-stock&f.status=draft", `.filter-bar > .menu > button`},
		{"bulk-modal", "/admin/products", ""},
		{"detail-relations", "/admin/products/1", ""},
		{"form-dropzone", "/admin/products/1/edit", ""},
	} {
		t.Run("phone/"+v.name, func(t *testing.T) {
			p.t = t
			open(v.path)
			if v.setup != "" {
				click(v.setup)
			}
			if v.name == "bulk-modal" {
				click(`tbody tr:first-child .sel-box`)
				p.waitFor("bulk bar", `String(!!document.querySelector(".bulk-bar .bulk-count"))`, "true")
				p.waitFor("bulk bar fits", noOverflow, "true")
				click(`.bulk-bar button[data-key="adjust-stock"]`)
				p.waitFor("action modal", `String(!!document.querySelector(".modal [name=delta]"))`, "true")
				p.waitFor("modal fits", `String(document.querySelector(".modal").getBoundingClientRect().right <= window.innerWidth)`, "true")
			}
			p.waitFor("no page overflow", noOverflow, "true")
			p.waitFor("breadcrumbs apart", crumbsApart, "apart")
			shot("p2-phone-" + v.name)
			p.noProblems()
		})
	}

	res, err := http.Get(srv.URL + "/admin/products")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if csp := res.Header.Get("Content-Security-Policy"); strings.Contains(csp, "unsafe-eval") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("CSP allows unsafe sources: %s", csp)
	}
}

// tinyPNG encodes a 2x2 PNG the browser can decode.
func tinyPNG(t *testing.T) string {
	t.Helper()
	m := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	for i := range m.Pix {
		m.Pix[i] = 0xa0
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// jsq quotes s as a JavaScript string literal, one code unit per byte.
func jsq(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c > 0x7e:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}
