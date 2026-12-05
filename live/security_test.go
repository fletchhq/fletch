package live

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
)

func TestSidIDMustBeCanonical(t *testing.T) {
	h := New(func() Component { return capView{} }, WithSecret([]byte("k")))
	sid := h.sign("AAAAAAAAAAAAAAAAAAAAAA", "x|y")
	if _, ok := h.verify(sid, "x|y"); !ok {
		t.Fatal("a sid does not verify for its own binding")
	}
	_, mac, _ := strings.Cut(sid, ".")
	if id, ok := h.verify("AAAAAAAAAAAAAAAAAAAAAA|x."+mac, "y"); ok {
		t.Fatalf("a sid re-split across the id/binding boundary verified as id %q", id)
	}
	for _, bad := range []string{"", ".", "." + mac, "AAAA." + mac, sid + "x", sid[:len(sid)-1], strings.Replace(sid, ".", "..", 1)} {
		if _, ok := h.verify(bad, "x|y"); ok {
			t.Fatalf("tampered sid %q verified", bad)
		}
	}
}

// manyView renders one handler per row; each Grow event adds rows.
type manyView struct{ rows int }

var manyTpl = slot.Template{Fingerprint: slot.Fingerprint([]string{"<p>x</p>"}, nil, nil), Statics: []string{"<p>x</p>"}}

func (v *manyView) Mount(*Ctx) error { return nil }
func (v *manyView) RenderSlots(*slot.Track) slot.Rendered {
	hs := map[string]slot.Handler{"h0": func(context.Context) error { v.rows += 10; return nil }}
	for i := range v.rows {
		hs["1.k"+strconv.Itoa(i)+".h0"] = func(context.Context) error { return nil }
	}
	return slot.Rendered{Template: manyTpl, Handlers: hs}
}

func TestHandlerTableIsCapped(t *testing.T) {
	newSrv := func(rows int) *httptest.Server {
		h := New(func() Component { return &manyView{rows: rows} }, WithSecret([]byte("k")), WithMaxHandlers(20))
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv
	}

	res, err := http.Get(newSrv(50).URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("dead render over the handler cap: %d, want 500", res.StatusCode)
	}

	srv := newSrv(5)
	res, err = http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	sid := capSidRE.FindStringSubmatch(string(b))[1]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"t":"join","sid":"`+sid+`","fp":"`+manyTpl.Fingerprint+`"}`))
	if _, f, err := c.Read(ctx); err != nil || !strings.Contains(string(f), `"t":"mount"`) {
		t.Fatalf("join: %s %v", f, err)
	}
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"t":"evt","ref":1,"h":"h0"}`))
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"t":"evt","ref":2,"h":"h0"}`))
	var frames []string
	for {
		_, f, err := c.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) != websocket.StatusInternalError {
				t.Fatalf("close = %v, want internal error; frames %v", err, frames)
			}
			break
		}
		frames = append(frames, string(f))
	}
	if len(frames) != 2 || !strings.Contains(frames[1], `"code":"W6012"`) {
		t.Fatalf("frames after growing past the cap: %v", frames)
	}
}

func TestInvalidUTF8TextFailsTheConnection(t *testing.T) {
	c := newCapHarness(t)
	conn, first := c.join(c.render(), 0)
	if !strings.Contains(first, `"t":"mount"`) {
		t.Fatalf("join: %s", first)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = conn.Write(ctx, websocket.MessageText, []byte("{\"t\":\"ping\",\"x\":\"\xff\xfe\"}"))
	_, f, err := conn.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusInvalidFramePayloadData {
		t.Fatalf("after invalid UTF-8 text: frame %q err %v, want close 1007", f, err)
	}
}
