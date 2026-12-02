package live_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
)

var linkTpl = tpl([]string{`<a data-fa="0:href 1:onclick"`, ``, `>x</a>`}, []slot.SlotKind{slot.Attr, slot.Attr}, []string{"href", "onclick"})

type linkPage struct{ href string }

func (p *linkPage) Mount(*live.Ctx) error { p.href = "/ok"; return nil }

func (p *linkPage) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{
		Template: linkTpl,
		Dynamic:  map[int]any{0: p.href, 1: "alert(1)"},
		Handlers: map[string]slot.Handler{"h0": func(context.Context) error { p.href = "\tjavascript:alert(1)"; return nil }},
	}
}

func TestUnsafeAttrsNeverReachTheClient(t *testing.T) {
	h := &harness{t: t}
	mux := http.NewServeMux()
	mux.Handle("/page", live.New(func() live.Component { return &linkPage{} }))
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)

	body, sid, _ := h.deadRender()
	if !strings.Contains(body, `<a data-fa="0:href 1:onclick" href="/ok">x</a>`) {
		t.Fatalf("dead render:\n%s", body)
	}
	c := h.join(map[string]any{"sid": sid, "fp": "stale"})
	if f := h.recv(c); !strings.Contains(f, `"1":false`) || strings.Contains(f, "alert") {
		t.Fatalf("rerender mount: %s", f)
	}
	h.send(c, map[string]any{"t": "evt", "ref": 1, "h": "h0"})
	h.expect(c, `{"d":{"0":"`+slot.UnsafeURL+`"},"ref":1,"seq":2,"t":"diff"}`)
}
