package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
)

// nopWriter is a ResponseWriter that discards everything, so a benchmark
// measures the router and not a recorder.
type nopWriter struct{ h http.Header }

func (w *nopWriter) Header() http.Header         { return w.h }
func (w *nopWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *nopWriter) WriteHeader(int)             {}

func newNopWriter() *nopWriter { return &nopWriter{h: http.Header{}} }

type item struct {
	ID    int
	Title string
	Done  bool
}

// page is a Live view written in the shape crest gen emits: a counter and a
// keyed list of tasks whose rows toggle a boolean.
type page struct {
	Count int
	Items []*item
}

func tpl(statics []string, kinds []slot.SlotKind, names []string) slot.Template {
	return slot.Template{Fingerprint: slot.Fingerprint(statics, kinds, names), Statics: statics, Kinds: kinds, Names: names}
}

var (
	rowTpl = tpl(
		[]string{`<li data-fa="0:class 1:data-f-click"`, ``, `><!--f2-->`, `<!--/f2--></li>`},
		[]slot.SlotKind{slot.Attr, slot.Attr, slot.Text}, []string{"class", "data-f-click", ""})
	rootTpl = tpl([]string{
		`<main><h1><!--f0-->`,
		`<!--/f0--></h1><ul><!--f1-->`,
		`<!--/f1--></ul></main>`,
	}, []slot.SlotKind{slot.Text, slot.List}, []string{"", ""})
)

func (p *page) Mount(*live.Ctx) error {
	p.Items = []*item{{ID: 1, Title: "Write ADR"}, {ID: 2, Title: "Ship runtime"}, {ID: 3, Title: "Bench router"}}
	return nil
}

func (p *page) Toggle(_ context.Context, id int) error {
	for _, it := range p.Items {
		if it.ID == id {
			it.Done = !it.Done
		}
	}
	return nil
}

func (p *page) RenderSlots(t *slot.Track) slot.Rendered {
	h := map[string]slot.Handler{}
	d := map[int]any{}
	if t.Dirty("Count") {
		d[0] = strconv.Itoa(p.Count)
	}
	l := &slot.Keyed{Template: rowTpl}
	for _, it := range p.Items {
		key := strconv.Itoa(it.ID)
		pre := "1.k" + key + "."
		l.Items = append(l.Items, slot.Item{Key: key, Dynamic: map[int]any{0: map[bool]string{true: "done"}[it.Done], 1: pre + "h0", 2: it.Title}})
		h[pre+"h0"] = func(ctx context.Context) error { return p.Toggle(ctx, it.ID) }
	}
	d[1] = l
	return slot.Rendered{Template: rootTpl, Dynamic: d, Signals: map[int]any{}, Handlers: h}
}

func newPageHandler() *live.Handler {
	return live.New(func() live.Component { return &page{} }, live.WithSecret([]byte("bench secret")))
}

func attr(body, name string) string {
	_, rest, ok := strings.Cut(body, name)
	if !ok {
		return ""
	}
	v, _, _ := strings.Cut(rest, `"`)
	return v
}

// sseClient drives a Live session over SSE+POST, the transport whose frames
// are exactly the WebSocket frames.
type sseClient struct {
	tb     testing.TB
	srv    *httptest.Server
	stream string
	lines  *bufio.Scanner
	cancel context.CancelFunc
	ref    int
}

func newSSEClient(tb testing.TB) *sseClient {
	tb.Helper()
	srv := httptest.NewServer(newPageHandler())
	tb.Cleanup(srv.Close)
	res, err := http.Get(srv.URL)
	if err != nil {
		tb.Fatal(err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(res.Body)
	res.Body.Close()
	sid, fp := attr(buf.String(), `data-f-sid="`), attr(buf.String(), `data-f-fp="`)
	if sid == "" || fp == "" {
		tb.Fatalf("dead render has no session:\n%s", buf.String())
	}
	join, _ := json.Marshal(map[string]any{"t": "join", "sid": sid, "fp": fp})
	ctx, cancel := context.WithCancel(context.Background())
	tb.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, bytes.NewReader(join))
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	sres, err := http.DefaultClient.Do(req)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { sres.Body.Close() })
	sc := bufio.NewScanner(sres.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	c := &sseClient{tb: tb, srv: srv, lines: sc, cancel: cancel}
	var open struct{ C string }
	if err := json.Unmarshal([]byte(c.next()), &open); err != nil || open.C == "" {
		tb.Fatalf("first frame is not open: %v", err)
	}
	c.stream = open.C
	c.next()
	return c
}

// next returns the data of the next SSE event.
func (c *sseClient) next() string {
	c.tb.Helper()
	type result struct {
		data string
		ok   bool
	}
	done := make(chan result, 1)
	go func() {
		for c.lines.Scan() {
			if v, ok := strings.CutPrefix(c.lines.Text(), "data: "); ok {
				done <- result{v, true}
				return
			}
		}
		done <- result{}
	}()
	select {
	case r := <-done:
		if !r.ok {
			c.tb.Fatal("stream ended")
		}
		return r.data
	case <-time.After(5 * time.Second):
		c.tb.Fatal("timed out waiting for a frame")
	}
	return ""
}

// toggle flips the first row's boolean and returns the diff frame it causes.
func (c *sseClient) toggle() string {
	c.tb.Helper()
	c.ref++
	b, _ := json.Marshal(map[string]any{"t": "evt", "c": c.stream, "ref": c.ref, "h": "1.k1.h0"})
	res, err := http.Post(c.srv.URL, "application/json", bytes.NewReader(b))
	if err != nil {
		c.tb.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		c.tb.Fatalf("event post = %d", res.StatusCode)
	}
	return c.next()
}
