package live

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live/client"
)

var payTpl = func() slot.Template {
	statics := []string{`<p id="n"><!--f0-->`, `<!--/f0--></p><div id="widget" data-f-ignore data-f-hook="Pay"></div>`}
	kinds := []slot.SlotKind{slot.Text}
	names := []string{""}
	return slot.Template{Fingerprint: slot.Fingerprint(statics, kinds, names), Statics: statics, Kinds: kinds, Names: names}
}()

type payView struct{ paid int }

func (v *payView) Mount(*Ctx) error { return nil }

func (v *payView) HandleEvent(c *Ctx, name string, payload json.RawMessage) error {
	switch name {
	case "accept.token":
		var p struct{ Token string }
		_ = json.Unmarshal(payload, &p)
		if p.Token != "tok_9" {
			return nil
		}
		v.paid++
		return c.PushEvent("paid", map[string]any{"ok": true, "n": v.paid})
	case "checkout.done":
		return c.Redirect("/thanks")
	}
	return nil
}

func (v *payView) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{Template: payTpl, Dynamic: map[int]any{0: strconv.Itoa(v.paid)}}
}

const shopPage = `<!doctype html><html><head><meta charset="utf-8"></head><body>
<script type="module">
import { registerHook } from "RUNTIME";
window.mounts = 0;
registerHook("Pay", {
  mounted() {
    window.payHook = this;
    this.el.dataset.marker = "m" + (++window.mounts);
    this.el.innerHTML = "<iframe title=pay></iframe>";
    this.handleEvent("paid", (d) => { this.el.dataset.paid = String(d.ok) + ":" + d.n; });
    this.pushEvent("accept.token", { token: "tok_9" });
  },
});
</script>
EMBED</body></html>`

// TestBrowserHooksIgnoreAndEmbed embeds a Live root in a plain page: the
// hook's pushEvent reaches HandleEvent, the view's PushEvent reaches the
// hook, the data-f-ignore widget survives a remount's full render, and
// Redirect navigates.
func TestBrowserHooksIgnoreAndEmbed(t *testing.T) {
	findChrome(t)
	lh := New(func() Component { return &payView{} })
	mux := http.NewServeMux()
	mux.Handle(client.Path(), client.Handler())
	mux.Handle("/live/cart", lh)
	mux.HandleFunc("/shop", func(w http.ResponseWriter, r *http.Request) {
		page := strings.NewReplacer("RUNTIME", client.Path(), "EMBED", string(EmbedHTML("/live/cart", ""))).Replace(shopPage)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	})
	mux.HandleFunc("/thanks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><p id="done">thanks</p>`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	page := launchChrome(t)

	page.call("Page.navigate", map[string]any{"url": srv.URL + "/shop"})
	page.waitFor("embedded root mounted from its endpoint", `document.querySelector("#n")?.textContent`, "1")
	page.waitFor("view PushEvent reached the hook", `document.querySelector("#widget").dataset.paid`, "true:1")
	page.waitFor("hook mounted once", `String(window.mounts)`, "1")

	lh.mu.Lock()
	var all []*session
	for _, s := range lh.sessions {
		all = append(all, s)
	}
	lh.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = lh.closeSessions(ctx, all, closeMsg{code: websocket.StatusGoingAway, reason: "test", change: SessionExpire})
	waitUntil(t, "the client to remount", func() bool {
		lh.mu.Lock()
		defer lh.mu.Unlock()
		for _, s := range lh.sessions {
			if s != all[0] {
				return true
			}
		}
		return false
	})
	page.waitFor("remount rendered", `document.querySelector("#n")?.textContent`, "0")
	page.waitFor("ignored widget kept across the full render", `document.querySelector("#widget").dataset.marker + "/" + document.querySelectorAll("#widget iframe").length`, "m1/1")
	page.waitFor("hook not mounted again", `String(window.mounts)`, "1")

	page.eval(`window.payHook.pushEvent("checkout.done")`)
	page.waitFor("server Redirect navigated", `location.pathname + ":" + (document.querySelector("#done")?.textContent || "")`, "/thanks:thanks")
}
