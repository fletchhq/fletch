package testkit

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
)

// waitTimeout bounds every wait for the server: a reply to an event, a
// reconnect, or a pushed frame an Expect is waiting for. It is real time;
// the virtual Clock never sleeps.
const waitTimeout = 5 * time.Second

var (
	sidRE = regexp.MustCompile(`data-f-sid="([^"]*)"`)
	fpRE  = regexp.MustCompile(`data-f-fp="([^"]*)"`)
	tagRE = regexp.MustCompile(`<([a-zA-Z][\w-]*)((?:[^>"]|"[^"]*")*)>`)
	atrRE = regexp.MustCompile(`([\w:@.-]+)(?:="([^"]*)")?`)
	cmtRE = regexp.MustCompile(`(?s)<!--.*?-->`)
	elmRE = regexp.MustCompile(`(?s)<[^>]*>`)
	wsRE  = regexp.MustCompile(`\s+`)
)

// LiveError is the error payload of a failed action or a refused join.
type LiveError struct {
	Code  string `json:"code"`
	Msg   string `json:"msg"`
	Field string `json:"field,omitempty"`
}

func (e *LiveError) String() string {
	if e.Field != "" {
		return fmt.Sprintf("%s: %s (%s)", e.Code, e.Msg, e.Field)
	}
	return e.Code + ": " + e.Msg
}

// LiveOption configures a Live session.
type LiveOption func(*liveConfig)

type liveConfig struct{ header http.Header }

// WithHeader sends a header with the page request and the WebSocket upgrade,
// such as a session Cookie.
func WithHeader(name, value string) LiveOption {
	return func(c *liveConfig) { c.header.Add(name, value) }
}

type wireFrame struct {
	T      string            `json:"t"`
	Seq    int               `json:"seq"`
	Ref    int               `json:"ref"`
	Rec    string            `json:"rec"`
	Sid    string            `json:"sid"`
	D      json.RawMessage   `json:"d"`
	Err    *LiveError        `json:"err"`
	Frames []json.RawMessage `json:"frames"`
}

// LiveSession is a Live page driven in process: the dead render, the
// WebSocket join, events, and the diffs that come back. It mirrors the
// rendered tree by applying every diff, so HTML and Text are what the
// browser would show for the server-rendered markup. It does not run the
// client script: data-f-show, data-f-text, data-f-attr, and data-f-bind
// bindings are not evaluated.
type LiveSession struct {
	tb   testing.TB
	srv  *MemServer
	base string
	path string
	hdr  http.Header

	sid string
	seq int
	ref int

	conn   *websocket.Conn
	cancel context.CancelFunc
	in     chan []byte
	closed bool

	tpls    map[string]slot.Template
	root    *slot.Rendered
	signals map[string]any
	form    map[string]string

	lastDiff []byte
	lastErr  *LiveError
	rec      string
	deadHTML string
}

// Live opens a Live page of the app at path.
func (tk *TK) Live(path string, opts ...LiveOption) *LiveSession {
	tk.tb.Helper()
	srv := tk.Server()
	return openLive(tk.tb, srv, path, opts)
}

// OpenLive serves h on an in-memory server and opens the Live page at path.
// h may be a fletch.App's Handler, a router, or a *live.Handler (use path
// "/" or whatever it is mounted at). The server closes when the test ends.
func OpenLive(tb testing.TB, h http.Handler, path string, opts ...LiveOption) *LiveSession {
	tb.Helper()
	srv := newMemServer(h)
	tb.Cleanup(srv.Close)
	return openLive(tb, srv, path, opts)
}

func openLive(tb testing.TB, srv *MemServer, path string, opts []LiveOption) *LiveSession {
	tb.Helper()
	cfg := liveConfig{header: http.Header{}}
	for _, o := range opts {
		o(&cfg)
	}
	s := &LiveSession{
		tb: tb, srv: srv, base: srv.URL, path: path, hdr: cfg.header,
		tpls: map[string]slot.Template{}, signals: map[string]any{}, form: map[string]string{},
	}
	tb.Cleanup(s.Close)

	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if err != nil {
		tb.Fatalf("testkit: %v", err)
	}
	req.Header = cfg.header.Clone()
	res, err := srv.Client().Do(req)
	if err != nil {
		tb.Fatalf("testkit: GET %s: %v", path, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	sid, fp := sidRE.FindSubmatch(body), fpRE.FindSubmatch(body)
	if res.StatusCode != http.StatusOK || sid == nil || fp == nil || len(sid[1]) == 0 {
		tb.Fatalf("testkit: GET %s is not a Live page: %d\n%s", path, res.StatusCode, body)
	}
	s.sid, s.deadHTML = string(sid[1]), string(body)

	// An unknown fingerprint makes the server answer the join with a full
	// render of the same session, which is the tree the driver mirrors.
	s.connect("", nil)
	s.awaitFrame(func(f wireFrame) bool { return f.T == "mount" })
	return s
}

// connect dials the WebSocket and joins. last is nil for the first join.
func (s *LiveSession) connect(fp string, last *int) {
	s.tb.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dctx, dcancel := context.WithTimeout(ctx, waitTimeout)
	defer dcancel()
	conn, _, err := websocket.Dial(dctx, "ws"+strings.TrimPrefix(s.base, "http")+s.path, &websocket.DialOptions{HTTPClient: s.srv.Client(), HTTPHeader: s.hdr.Clone()})
	if err != nil {
		cancel()
		s.tb.Fatalf("testkit: dialing %s: %v", s.path, err)
	}
	conn.SetReadLimit(8 << 20)
	join := map[string]any{"t": "join", "sid": s.sid, "fp": fp, "url": s.path}
	if last != nil {
		join["last"] = *last
	}
	s.conn, s.cancel = conn, cancel
	s.in = make(chan []byte, 256)
	s.send(join)
	in := s.in
	go func() {
		defer close(in)
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				return
			}
			select {
			case in <- b:
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (s *LiveSession) send(v any) {
	s.tb.Helper()
	b, _ := json.Marshal(v)
	if err := s.conn.Write(context.Background(), websocket.MessageText, b); err != nil {
		s.tb.Fatalf("testkit: sending %s: %v", b, err)
	}
}

// Close ends the session's connection. The test cleanup calls it too.
func (s *LiveSession) Close() {
	if s.closed {
		return
	}
	s.closed = true
	s.disconnect()
}

func (s *LiveSession) disconnect() {
	if s.conn != nil {
		s.conn.Close(websocket.StatusNormalClosure, "")
		_ = s.conn.CloseNow()
		s.cancel()
		s.conn = nil
	}
}

// Disconnect drops the socket the way a lost network does, keeping the
// session id and the last applied sequence for Reconnect. Frames the server
// pushes meanwhile wait in its replay ring.
func (s *LiveSession) Disconnect() {
	s.tb.Helper()
	s.pump()
	s.disconnect()
	time.Sleep(20 * time.Millisecond)
}

// Reconnect drops the socket if it is open and rejoins with the session id
// and the last applied sequence, as the browser runtime does. The server
// replays the frames missed, or sends a full render when they are gone; it
// returns after that answer is applied. Recovery says which.
func (s *LiveSession) Reconnect() {
	s.tb.Helper()
	s.pump()
	s.disconnect()
	s.rejoin(s.seq)
}

// ReconnectFrom is Reconnect claiming the client last applied last, to
// test replay of frames it already has or has lost.
func (s *LiveSession) ReconnectFrom(last int) {
	s.tb.Helper()
	s.pump()
	s.disconnect()
	s.rejoin(last)
}

// Rejoin joins again after Disconnect.
func (s *LiveSession) Rejoin() {
	s.tb.Helper()
	s.rejoin(s.seq)
}

func (s *LiveSession) rejoin(last int) {
	s.tb.Helper()
	time.Sleep(20 * time.Millisecond)
	s.connect(s.root.Fingerprint, &last)
	s.awaitFrame(func(f wireFrame) bool { return f.T == "resume" || f.T == "mount" })
}

// Recovery reports how the last join was answered: "replay" (missed frames
// were resent), "rerender" (same session, full render), or "remount" (the
// session was gone and Mount ran again).
func (s *LiveSession) Recovery() string { return s.rec }

// Seq is the sequence number of the last frame applied.
func (s *LiveSession) Seq() int { return s.seq }

// pump applies every frame already received.
func (s *LiveSession) pump() {
	for {
		select {
		case b, ok := <-s.in:
			if !ok {
				return
			}
			s.apply(b)
		default:
			return
		}
	}
}

// awaitFrame applies frames until done reports one that ends the wait.
func (s *LiveSession) awaitFrame(done func(wireFrame) bool) wireFrame {
	s.tb.Helper()
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()
	for {
		select {
		case b, ok := <-s.in:
			if !ok {
				s.tb.Fatalf("testkit: the connection closed while waiting for the server (last error: %v)", s.lastErr)
			}
			f := s.apply(b)
			if done(f) {
				return f
			}
		case <-timer.C:
			s.tb.Fatalf("testkit: timed out waiting for the server")
		}
	}
}

// Click clicks the element that target names and waits for the server's
// answer. target is a handler ref as in data-f-click (for example "h0" or
// "1.k2.h0"), or a simple selector (tag, #id, .class, [attr], [attr=value],
// combined as in button#save.primary[name=x]), or "text=Label" for the
// first clickable element whose text contains Label.
func (s *LiveSession) Click(target string) {
	s.tb.Helper()
	s.event("click", target, nil)
}

// Submit submits the form that target names (as for Click, with the
// data-f-submit handler) with values, over the values set by Fill.
func (s *LiveSession) Submit(target string, values map[string]string) {
	s.tb.Helper()
	form := map[string]string{}
	for k, v := range s.form {
		form[k] = v
	}
	for k, v := range values {
		form[k] = v
	}
	s.event("submit", target, form)
}

// SetSignal sets a signal the way the page script does when a handler such
// as on:click={$open = true} runs in the browser: the value is applied to the
// mirror at once, and the server hears of it only through the "state" of the
// next event, which carries every signal of the mirror.
func (s *LiveSession) SetSignal(id string, v any) {
	s.pump()
	s.signals[id] = v
}

// Fill sets the value of the named form control for the next Submit.
func (s *LiveSession) Fill(name, value string) { s.form[name] = value }

func (s *LiveSession) event(typ, target string, form map[string]string) {
	s.tb.Helper()
	s.pump()
	h := s.handler(typ, target)
	s.ref++
	ref := s.ref
	m := map[string]any{"t": "evt", "ref": ref, "h": h}
	if form != nil {
		m["form"] = form
	}
	if len(s.signals) > 0 {
		m["state"] = maps.Clone(s.signals)
	}
	s.lastErr = nil
	s.send(m)
	s.awaitFrame(func(f wireFrame) bool { return f.Ref == ref && (f.T == "diff" || f.T == "err") })
}

// handler resolves target to the handler ref of an event of type typ.
func (s *LiveSession) handler(typ, target string) string {
	s.tb.Helper()
	attr := "data-f-" + typ
	doc := s.HTML()
	if strings.Contains(doc, attr+`="`+html.EscapeString(target)+`"`) {
		return target
	}
	for _, el := range elements(cmtRE.ReplaceAllString(doc, "")) {
		if el.attrs[attr] == "" {
			continue
		}
		if matches(el, target) {
			return el.attrs[attr]
		}
	}
	s.tb.Fatalf("testkit: no element with %s matches %q in:\n%s", attr, target, doc)
	return ""
}

type element struct {
	tag   string
	attrs map[string]string
	text  string
}

func elements(doc string) []element {
	var out []element
	for _, m := range tagRE.FindAllStringSubmatchIndex(doc, -1) {
		el := element{tag: strings.ToLower(doc[m[2]:m[3]]), attrs: map[string]string{}}
		for _, a := range atrRE.FindAllStringSubmatch(doc[m[4]:m[5]], -1) {
			el.attrs[strings.ToLower(a[1])] = html.UnescapeString(a[2])
		}
		rest := doc[m[1]:]
		if i := strings.Index(rest, "<"); i >= 0 {
			rest = rest[:i]
		}
		el.text = strings.TrimSpace(html.UnescapeString(rest))
		out = append(out, el)
	}
	return out
}

var selRE = regexp.MustCompile(`^([a-zA-Z][\w-]*)?((?:[#.][\w-]+|\[[^\]]+\])*)$`)

func matches(el element, sel string) bool {
	if label, ok := strings.CutPrefix(sel, "text="); ok {
		return strings.Contains(el.text, label)
	}
	m := selRE.FindStringSubmatch(sel)
	if m == nil {
		return false
	}
	if m[1] != "" && !strings.EqualFold(m[1], el.tag) {
		return false
	}
	rest := m[2]
	for rest != "" {
		switch rest[0] {
		case '#':
			n := tokenEnd(rest[1:])
			if el.attrs["id"] != rest[1:1+n] {
				return false
			}
			rest = rest[1+n:]
		case '.':
			n := tokenEnd(rest[1:])
			if !containsWord(el.attrs["class"], rest[1:1+n]) {
				return false
			}
			rest = rest[1+n:]
		case '[':
			end := strings.IndexByte(rest, ']')
			name, val, hasVal := strings.Cut(rest[1:end], "=")
			got, present := el.attrs[strings.ToLower(name)]
			if !present || hasVal && got != strings.Trim(val, `"'`) {
				return false
			}
			rest = rest[end+1:]
		}
	}
	return true
}

func tokenEnd(s string) int {
	for i, c := range s {
		if c == '#' || c == '.' || c == '[' {
			return i
		}
	}
	return len(s)
}

func containsWord(list, word string) bool {
	for _, w := range strings.Fields(list) {
		if w == word {
			return true
		}
	}
	return false
}

// apply decodes one frame and updates the mirror.
func (s *LiveSession) apply(b []byte) wireFrame {
	s.tb.Helper()
	var f wireFrame
	if err := json.Unmarshal(b, &f); err != nil {
		s.tb.Fatalf("testkit: bad frame %s: %v", b, err)
	}
	switch f.T {
	case "mount":
		s.seq = f.Seq
		s.rec = f.Rec
		if f.Sid != "" {
			s.sid = f.Sid
		}
		s.applyPayload(f.D, true)
	case "diff":
		s.seq = f.Seq
		s.lastDiff = append([]byte(nil), b...)
		if f.Err != nil {
			s.lastErr = f.Err
		}
		s.applyPayload(f.D, false)
	case "resume":
		s.seq = f.Seq
		s.rec = f.Rec
		for _, raw := range f.Frames {
			s.apply(raw)
		}
		s.seq = f.Seq
	case "err":
		var e LiveError
		_ = json.Unmarshal(f.D, &e)
		s.lastErr = &e
	}
	return f
}

func (s *LiveSession) applyPayload(raw json.RawMessage, mount bool) {
	s.tb.Helper()
	var d map[string]json.RawMessage
	if err := json.Unmarshal(raw, &d); err != nil {
		s.tb.Fatalf("testkit: bad payload %s: %v", raw, err)
	}
	if p, ok := d["p"]; ok {
		var tpls map[string]struct {
			S  []string `json:"s"`
			SK []string `json:"sk"`
			SN []string `json:"sn"`
		}
		_ = json.Unmarshal(p, &tpls)
		for fp, t := range tpls {
			tpl := slot.Template{Fingerprint: fp, Statics: t.S, Names: t.SN}
			for _, k := range t.SK {
				tpl.Kinds = append(tpl.Kinds, s.kind(k))
			}
			s.tpls[fp] = tpl
		}
	}
	if mount {
		s.signals = map[string]any{}
	}
	if fpRaw, ok := d["fp"]; ok {
		var fp string
		_ = json.Unmarshal(fpRaw, &fp)
		tpl := s.tpls[fp]
		keep := s.root != nil && s.root.Fingerprint == fp && len(tpl.Kinds) > 0 && !hasSlotKeys(d)
		switch {
		case keep:
		case s.root != nil && !mount && s.root.Fingerprint == fp:
			s.patch(s.root, d)
		default:
			s.root = s.build(fp, d)
		}
	} else if s.root != nil {
		s.patch(s.root, d)
	}
	if sig, ok := d["sig"]; ok {
		var m map[string]any
		_ = json.Unmarshal(sig, &m)
		for id, v := range m {
			if v == nil {
				delete(s.signals, id)
			} else {
				s.signals[id] = v
			}
		}
	}
}

func hasSlotKeys(d map[string]json.RawMessage) bool {
	for k := range d {
		if _, err := strconv.Atoi(k); err == nil {
			return true
		}
	}
	return false
}

func (s *LiveSession) kind(name string) slot.SlotKind {
	for k := slot.Text; k <= slot.Component; k++ {
		if b, _ := k.MarshalText(); string(b) == name {
			return k
		}
	}
	s.tb.Fatalf("testkit: unknown slot kind %q", name)
	return 0
}

// build makes the scope of template fp from a full payload.
func (s *LiveSession) build(fp string, d map[string]json.RawMessage) *slot.Rendered {
	tpl, ok := s.tpls[fp]
	if !ok {
		s.tb.Fatalf("testkit: the server used template %q before sending it", fp)
	}
	r := &slot.Rendered{Template: tpl, Dynamic: map[int]any{}}
	s.patch(r, d)
	return r
}

// patch applies the slot values present in d to r.
func (s *LiveSession) patch(r *slot.Rendered, d map[string]json.RawMessage) {
	for i, k := range r.Kinds {
		raw, ok := d[strconv.Itoa(i)]
		if !ok {
			continue
		}
		r.Dynamic[i] = s.value(k, raw, r.Dynamic[i])
	}
}

func (s *LiveSession) value(k slot.SlotKind, raw json.RawMessage, old any) any {
	switch k {
	case slot.Text:
		var v string
		_ = json.Unmarshal(raw, &v)
		return v
	case slot.Attr:
		var v any
		_ = json.Unmarshal(raw, &v)
		return v
	case slot.Block, slot.Component:
		if string(raw) == "null" {
			return nil
		}
		var d map[string]json.RawMessage
		_ = json.Unmarshal(raw, &d)
		if t, ok := d["t"]; ok {
			var fp string
			_ = json.Unmarshal(t, &fp)
			return s.build(fp, d)
		}
		prev, _ := old.(*slot.Rendered)
		if prev == nil {
			s.tb.Fatalf("testkit: partial update of an empty block: %s", raw)
		}
		s.patch(prev, d)
		return prev
	case slot.List:
		return s.list(raw, old)
	}
	return nil
}

func (s *LiveSession) list(raw json.RawMessage, old any) any {
	var l struct {
		T  string                     `json:"t"`
		KC int                        `json:"kc"`
		K  map[string]json.RawMessage `json:"k"`
		KT string                     `json:"kt"`
	}
	_ = json.Unmarshal(raw, &l)
	row := func(tpl slot.Template, raw json.RawMessage, prev map[int]any) map[int]any {
		var d map[string]json.RawMessage
		_ = json.Unmarshal(raw, &d)
		r := &slot.Rendered{Template: tpl, Dynamic: prev}
		if r.Dynamic == nil {
			r.Dynamic = map[int]any{}
		}
		s.patch(r, d)
		return r.Dynamic
	}
	if l.T != "" {
		out := &slot.Keyed{Template: s.tpls[l.T], Items: make([]slot.Item, l.KC)}
		for i := range out.Items {
			if r, ok := l.K[strconv.Itoa(i)]; ok {
				out.Items[i].Dynamic = row(out.Template, r, nil)
			}
		}
		return out
	}
	prev, _ := old.(*slot.Keyed)
	if prev == nil {
		prev = &slot.Keyed{}
	}
	out := &slot.Keyed{Template: prev.Template, Items: make([]slot.Item, l.KC)}
	for i := range out.Items {
		raw, has := l.K[strconv.Itoa(i)]
		var meta struct {
			KN int  `json:"kn"`
			KM *int `json:"km"`
		}
		if has {
			_ = json.Unmarshal(raw, &meta)
		}
		switch {
		case has && meta.KN == 1:
			tpl := out.Template
			if l.KT != "" {
				tpl = s.tpls[l.KT]
				out.Template = tpl
			}
			out.Items[i].Dynamic = row(tpl, raw, nil)
		default:
			from := i
			if meta.KM != nil {
				from = *meta.KM
			}
			if from >= len(prev.Items) {
				s.tb.Fatalf("testkit: list row %d refers to missing old row %d", i, from)
			}
			item := prev.Items[from]
			if has {
				item.Dynamic = row(out.Template, raw, item.Dynamic)
			}
			out.Items[i] = item
		}
	}
	return out
}

// HTML returns the mirrored markup of the page, with Live's anchor comments.
func (s *LiveSession) HTML() string {
	s.tb.Helper()
	s.pump()
	return s.html()
}

func (s *LiveSession) html() string {
	if s.root == nil {
		return ""
	}
	var b strings.Builder
	_ = slot.WriteHTML(&b, s.root)
	return b.String()
}

// DeadRender returns the HTML the server sent for the first GET.
func (s *LiveSession) DeadRender() string { return s.deadHTML }

// Text returns the visible text of the page: tags and comments removed,
// entities decoded, whitespace collapsed.
func (s *LiveSession) Text() string {
	s.tb.Helper()
	return textOf(s.HTML())
}

func textOf(doc string) string {
	doc = cmtRE.ReplaceAllString(doc, "")
	doc = elmRE.ReplaceAllString(doc, " ")
	return strings.TrimSpace(wsRE.ReplaceAllString(html.UnescapeString(doc), " "))
}

// Signal returns the server's value of the signal with this id (the keys of
// data-f-sig: "0", "1", ...), or nil when the page has no such signal.
func (s *LiveSession) Signal(name string) any {
	s.tb.Helper()
	s.pump()
	return s.signals[name]
}

// Signals returns a copy of every signal value by id.
func (s *LiveSession) Signals() map[string]any {
	s.tb.Helper()
	s.pump()
	out := make(map[string]any, len(s.signals))
	for k, v := range s.signals {
		out[k] = v
	}
	return out
}

// LastError is the error of the last event or the last diff that carried
// one, or nil.
func (s *LiveSession) LastError() *LiveError {
	s.tb.Helper()
	s.pump()
	return s.lastErr
}

// Diff is the last diff frame the server sent.
type Diff struct {
	tb  testing.TB
	raw []byte
}

// LastDiff returns the last diff frame received, whether the answer to an
// event or pushed.
func (s *LiveSession) LastDiff() *Diff {
	s.tb.Helper()
	s.pump()
	return &Diff{tb: s.tb, raw: s.lastDiff}
}

// Bytes returns the frame exactly as it was sent over the wire.
func (d *Diff) Bytes() []byte { return d.raw }

// Len is the frame's size in bytes.
func (d *Diff) Len() int { return len(d.raw) }

// BytesAtMost fails the test when the frame is larger than n bytes or when
// no diff was received.
func (d *Diff) BytesAtMost(n int) {
	d.tb.Helper()
	if d.raw == nil {
		d.tb.Fatalf("testkit: no diff was received")
	}
	if len(d.raw) > n {
		d.tb.Fatalf("testkit: the diff is %d bytes, over the budget of %d:\n%s", len(d.raw), n, d.raw)
	}
}

// Expectation asserts on a session, waiting up to five seconds of real time
// for frames the server pushes.
type Expectation struct{ s *LiveSession }

// Expect returns assertions for the session.
func (s *LiveSession) Expect() Expectation { return Expectation{s} }

func (e Expectation) eventually(what string, ok func() bool, got func() string) {
	e.s.tb.Helper()
	deadline := time.Now().Add(waitTimeout)
	for {
		e.s.pump()
		if ok() {
			return
		}
		if time.Now().After(deadline) {
			e.s.tb.Fatalf("testkit: expected %s; page is:\n%s", what, got())
		}
		select {
		case b, open := <-e.s.in:
			if open {
				e.s.apply(b)
			} else {
				time.Sleep(10 * time.Millisecond)
			}
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Text waits until the page's visible text contains want.
func (e Expectation) Text(want string) {
	e.s.tb.Helper()
	e.eventually(fmt.Sprintf("the text to contain %q", want),
		func() bool { return strings.Contains(textOf(e.s.html()), want) }, func() string { return textOf(e.s.html()) })
}

// NoText waits until the page's visible text no longer contains text, and
// fails if it still does after the wait.
func (e Expectation) NoText(text string) {
	e.s.tb.Helper()
	e.eventually(fmt.Sprintf("the text not to contain %q", text),
		func() bool { return !strings.Contains(textOf(e.s.html()), text) }, func() string { return textOf(e.s.html()) })
}

// HTML waits until the page's markup contains want.
func (e Expectation) HTML(want string) {
	e.s.tb.Helper()
	e.eventually(fmt.Sprintf("the HTML to contain %q", want),
		func() bool { return strings.Contains(e.s.html(), want) }, e.s.html)
}

// CleanHTML waits until the page's markup, with Crest slot markers and
// data-fa attribute maps removed, contains want.
func (e Expectation) CleanHTML(want string) {
	e.s.tb.Helper()
	e.eventually(fmt.Sprintf("the clean HTML to contain %q", want),
		func() bool { return strings.Contains(cleanHTML(e.s.html()), want) },
		func() string { return cleanHTML(e.s.html()) })
}

// Attr waits until an element matching selector (the selectors of Click, such
// as "button#save" or "[data-rating=love]") has attribute name equal to
// value, whatever the order of its attributes.
func (e Expectation) Attr(selector, name, value string) {
	e.s.tb.Helper()
	name = strings.ToLower(name)
	e.eventually(fmt.Sprintf("an element %q with %s=%q", selector, name, value),
		func() bool {
			for _, el := range elements(cmtRE.ReplaceAllString(e.s.html(), "")) {
				if v, ok := el.attrs[name]; ok && v == value && matches(el, selector) {
					return true
				}
			}
			return false
		}, func() string { return cleanHTML(e.s.html()) })
}

var (
	slotRE = regexp.MustCompile(`<!--/?f\d+-->`)
	faRE   = regexp.MustCompile(`\s+data-fa="[^"]*"`)
)

func cleanHTML(doc string) string {
	return faRE.ReplaceAllString(slotRE.ReplaceAllString(doc, ""), "")
}

// Signal waits until the signal's value equals want, compared as JSON.
func (e Expectation) Signal(name string, want any) {
	e.s.tb.Helper()
	w, _ := json.Marshal(want)
	cur := func() string { b, _ := json.Marshal(e.s.signals[name]); return string(b) }
	e.eventually(fmt.Sprintf("signal %s to be %s", name, w),
		func() bool { return cur() == string(w) }, func() string { return fmt.Sprint(sortedSignals(e.s.signals)) })
}

// Error fails the test unless the last event failed with this code.
func (e Expectation) Error(code string) {
	e.s.tb.Helper()
	e.s.pump()
	if e.s.lastErr == nil || e.s.lastErr.Code != code {
		e.s.tb.Fatalf("testkit: last error = %v, want code %s", e.s.lastErr, code)
	}
}

func sortedSignals(m map[string]any) []string {
	var out []string
	for k, v := range m {
		out = append(out, fmt.Sprintf("%s=%v", k, v))
	}
	sort.Strings(out)
	return out
}
