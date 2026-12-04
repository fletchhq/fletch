package shop_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/examples/admin/shop"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/router/secure"
)

const (
	alpineReady = `String(!!(window.Alpine && document.querySelector("[data-admin-panel]")))`
	noOverflow  = `String(document.documentElement.scrollWidth <= window.innerWidth && document.body.scrollWidth <= window.innerWidth)`
	// crumbsClean is "ok" when no two breadcrumbs overlap and the trail
	// stays inside the viewport.
	crumbsClean = `(() => {
		const r = [...document.querySelectorAll(".crumbs li")].map((e) => e.getBoundingClientRect()).filter((b) => b.width > 0);
		for (let i = 0; i < r.length; i++) for (let j = i + 1; j < r.length; j++) {
			const a = r[i], b = r[j];
			if (a.left < b.right - 0.5 && b.left < a.right - 0.5 && a.top < b.bottom - 0.5 && b.top < a.bottom - 0.5) return "overlap " + i + "/" + j;
		}
		const n = document.querySelector(".crumbs");
		return n && n.getBoundingClientRect().right > window.innerWidth + 0.5 ? "offscreen" : "ok";
	})()`
	// chartsAccessible is "ok" when every chart is an image with a name and
	// a title, and no chart element carries a style attribute.
	chartsAccessible = `(() => {
		const cs = [...document.querySelectorAll("svg.chart")];
		if (!cs.length) return "no charts";
		for (const c of cs) if (c.getAttribute("role") !== "img" || !c.getAttribute("aria-label") || !c.querySelector("title")) return "bad chart " + c.outerHTML.slice(0, 80);
		return document.querySelector("svg.chart[style], svg.chart [style]") ? "style attribute" : "ok";
	})()`
)

// TestPhase3InBrowser loads the dashboard, an index, a detail page with a
// relation, a form, the custom pages, and the partner portal in headless
// Chrome under admin.StrictCSP, in light and dark mode, then drives the
// Cmd+K palette and checks the phone layout. It fails on any CSP
// violation, console or page error, page overflow, or overlapping
// breadcrumbs. Set ADMIN_SCREENS to a directory to keep screenshots.
func TestPhase3InBrowser(t *testing.T) {
	db := sqlite.Memory(t)
	ctx := context.Background()
	if err := shop.Migrate(ctx, db.StdDB(), nock.SQLite); err != nil {
		t.Fatal(err)
	}
	if err := shop.Seed(ctx, db); err != nil {
		t.Fatal(err)
	}
	who := admin.WithSubject(admintest.Subjects(bioSubjects()))
	back, err := shop.NewPanel(db.StdDB(), nock.SQLite, who)
	if err != nil {
		t.Fatal(err)
	}
	portal, err := shop.NewPartnerPanel(db.StdDB(), nock.SQLite, who)
	if err != nil {
		t.Fatal(err)
	}
	csrf, err := fletch.CSRF([]byte(csrfSecret))
	if err != nil {
		t.Fatal(err)
	}
	app := fletch.New(fletch.WithNock(db), fletch.WithAuth(admintest.Auth()))
	app.Use(secure.New(admin.StrictCSP()), csrf)
	if err := fletch.MountAdmin(app, back, portal); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)

	p := launchChrome(t)
	p.recordProblems()
	p.call("Network.enable", nil)
	as := func(user string) {
		p.call("Network.setExtraHTTPHeaders", map[string]any{"headers": map[string]string{admintest.UserHeader: user}})
	}
	desktop := func() {
		p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false})
	}
	open := func(path string) {
		p.navigate(srv.URL + path)
		p.waitFor("Alpine started", alpineReady, "true")
	}
	dir := os.Getenv("ADMIN_SCREENS")
	shot := func(name string) {
		if dir != "" {
			p.screenshot(filepath.Join(dir, name+".png"))
		}
	}

	views := []struct{ user, name, path, text string }{
		{"olive", "dashboard", "/admin", "Gross revenue"},
		{"olive", "index", "/admin/partners", "Sable Wellness Co."},
		{"olive", "detail-relations", "/admin/payout_runs/pr-2026-11-1?tab=lines", "$7,777.77"},
		{"olive", "form", "/admin/partners/north/edit", "W-9 on file"},
		{"olive", "settings", "/admin/pages/settings", "Save settings"},
		{"olive", "commission-run", "/admin/pages/commission-run", "Create run for approval"},
		{"olive", "fulfillment", "/admin/orders/ord_100/fulfillment", "Send to provider"},
		{"pat", "portal", "/partners", "Your order revenue"},
		{"pat", "portal-orders", "/partners/orders", "10422"},
	}
	desktop()
	for _, mode := range []struct{ scheme, canvas string }{{"light", "rgb(250, 250, 250)"}, {"dark", "rgb(9, 9, 11)"}} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": mode.scheme}}})
		for _, v := range views {
			t.Run(mode.scheme+"/"+v.name, func(t *testing.T) {
				p.t = t
				as(v.user)
				open(v.path)
				p.waitFor("canvas color", `getComputedStyle(document.body).backgroundColor`, mode.canvas)
				p.waitFor("content", fmt.Sprintf(`String(document.body.textContent.includes(%q))`, v.text), "true")
				if v.name == "dashboard" || v.name == "portal" {
					p.waitFor("widgets", `String(document.querySelectorAll(".widget").length > 0 && !document.querySelector(".widget-error"))`, "true")
				}
				if v.name == "dashboard" {
					p.waitFor("accessible charts", chartsAccessible, "ok")
				}
				p.waitFor("no page overflow", noOverflow, "true")
				if strings.Contains(serverHTML(t, srv.URL+v.path), "style=") {
					t.Errorf("%s renders a style attribute", v.path)
				}
				shot(v.name + "-" + mode.scheme)
				p.noProblems()
			})
		}

		t.Run(mode.scheme+"/palette", func(t *testing.T) {
			p.t = t
			as("olive")
			open("/admin/orders")
			p.eval(`(() => { window.dispatchEvent(new KeyboardEvent("keydown", {key: "k", metaKey: true, bubbles: true})); return "" })()`)
			p.waitFor("palette open", `String(getComputedStyle(document.querySelector(".palette-box")).display !== "none")`, "true")
			p.eval(`(() => { const i = document.querySelector(".palette-input input"); i.value = "sable"; i.dispatchEvent(new Event("input", {bubbles: true})); return "" })()`)
			p.waitFor("palette result", `[...document.querySelectorAll(".palette-item")].map((a) => a.getAttribute("href")).join(",")`, "/admin/partners/south")
			p.waitFor("no page overflow", noOverflow, "true")
			shot("palette-" + mode.scheme)
			p.eval(`(() => { document.querySelector(".palette-input input").dispatchEvent(new KeyboardEvent("keydown", {key: "Enter", bubbles: true})); return "" })()`)
			p.waitFor("palette navigates", `location.pathname`, "/admin/partners/south")
			p.noProblems()
		})

		t.Run(mode.scheme+"/palette-upline", func(t *testing.T) {
			p.t = t
			as("olive")
			open("/admin")
			p.eval(`(() => { window.dispatchEvent(new KeyboardEvent("keydown", {key: "k", ctrlKey: true, bubbles: true})); return "" })()`)
			p.waitFor("palette open", `String(getComputedStyle(document.querySelector(".palette-box")).display !== "none")`, "true")
			p.eval(`(() => { const i = document.querySelector(".palette-input input"); i.value = "Ursula"; i.dispatchEvent(new Event("input", {bubbles: true})); return "" })()`)
			p.waitFor("no match on a Sensitive field", `String(!!document.querySelector(".palette-empty") && !document.querySelector(".palette-item"))`, "true")
			p.noProblems()
		})
	}

	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": false})
	for _, v := range views {
		t.Run("phone/"+v.name, func(t *testing.T) {
			p.t = t
			as(v.user)
			open(v.path)
			p.waitFor("content", fmt.Sprintf(`String(document.body.textContent.includes(%q))`, v.text), "true")
			p.waitFor("no page overflow", noOverflow, "true")
			p.waitFor("clean breadcrumbs", crumbsClean, "ok")
			shot("phone-" + v.name)
			p.noProblems()
		})
	}
	t.Run("phone/palette", func(t *testing.T) {
		p.t = t
		as("olive")
		open("/admin/payout_runs/pr-2026-11-1")
		p.eval(`(() => { window.dispatchEvent(new KeyboardEvent("keydown", {key: "k", metaKey: true, bubbles: true})); return "" })()`)
		p.waitFor("palette open", `String(getComputedStyle(document.querySelector(".palette-box")).display !== "none")`, "true")
		p.waitFor("palette fits", `String(document.querySelector(".palette-box").getBoundingClientRect().right <= window.innerWidth)`, "true")
		p.waitFor("no page overflow", noOverflow, "true")
		shot("phone-palette")
		p.noProblems()
	})
}
