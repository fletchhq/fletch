package live

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/fletchhq/fletch/crest/slot"
)

// Wire format (JSON text frames).
//
// Client to server:
//
//	{"t":"join","sid":"...","fp":"...","last":7,"url":"/boards/42",
//	 "sig":{"2":"Fix login"},"form":{"title":"Fix login"}}
//	{"t":"evt","ref":4,"h":"3.k2.h0"}
//	{"t":"evt","ref":5,"h":"h3","form":{"title":"Fix login"},"sig":{"1":true},
//	 "state":{"0":""}}
//	{"t":"push","ref":6,"n":"checkout.done","p":{"id":7}}
//	{"t":"ping"}
//
// A join carries the client's signals and named form values; a remounted
// session hands them to the view's Recover. A submit event carries its
// form. An event's "sig" holds the client's values of the signals it set
// optimistically or binds; the diff after the action is computed against
// them, so it carries the server's values wherever they differ. "state"
// holds the client's other signals; its values of the view's Shared
// signals join "sig", so a Shared signal a local op changed is re-asserted
// too. Local signals in "state" are ignored. A push (a hook's pushEvent or
// $fletch.push) names an event and its payload for the view's HandleEvent.
//
// Server to client: mount, diff, resume, err, pong. Envelope keys: t type,
// seq server sequence, ref the client event ref, d payload. A mount's
// "rec" is "remount" (Mount ran again), "rerender" (same session, full
// render), or absent after a dead render that is still current. A remount
// carries "sid", the signed id of the new session, which replaces the one
// the client joins with. A resume with "rec":"replay" carries the missed
// frames. An event whose action fails gets its diff with "err" set to the
// error payload, in the same frame so a reconnect can never split them; it
// tells the client to roll back the optimistic ops it ran for that ref. A
// subscription batch that fails also sets "err". Diffs pushed by
// subscriptions have no ref.
//
// Over SSE+POST the same frames travel as SSE "data" lines. The join is the
// JSON body of a POST to the page with Accept: text/event-stream, and a
// Last-Event-ID header overrides its "last"; nothing of the join goes in
// the URL. The stream starts with {"t":"open","c":"<stream id>"}; events are
// POSTed as JSON with "c" set to that id and are answered 202, or with an
// err frame body (410 W6011 when the stream is gone, 403 W6007, 503 W6002).
// Frames that carry a seq set the SSE event id to it.
//
// A scope payload holds its dynamic slots by position ("0", "1", ...).
// In a diff, unchanged slots are omitted. Slot values:
//
//   - text: a string
//   - attr: a string, or a bool for presence
//   - block, component: null when empty; a full scope with "t" (template
//     fingerprint) when it is new or its template changed; otherwise a
//     partial scope with only the changed slots
//   - list: {"kc": row count, "k": {"<new index>": row}}. With "t" the list
//     is replaced and every row is full. Otherwise a missing row is the old
//     row at the same index, unchanged; "km" names the old index of a moved
//     row; "kn" marks a new full row, rendered with the "kt" template.
//
// Templates travel once per connection in the frame's "p" map:
// {"<fp>": {"s": statics, "sk": kinds, "sn": attr names}}. "sig" holds
// signal values by id; null deletes. A mount carries "fp", the root
// fingerprint; a mount with only "fp" means the dead render is current.
type encoder struct {
	sent map[string]bool
	p    map[string]any
}

func newEncoder() *encoder { return &encoder{sent: map[string]bool{}, p: map[string]any{}} }

func (e *encoder) tpl(t *slot.Template) string {
	if !e.sent[t.Fingerprint] {
		e.sent[t.Fingerprint] = true
		e.p[t.Fingerprint] = map[string]any{
			"s":  append([]string{}, t.Statics...),
			"sk": append([]slot.SlotKind{}, t.Kinds...),
			"sn": append([]string{}, t.Names...),
		}
	}
	return t.Fingerprint
}

// flush moves templates collected while encoding into payload d.
func (e *encoder) flush(d map[string]any) {
	if len(e.p) > 0 {
		d["p"] = e.p
		e.p = map[string]any{}
	}
}

func (e *encoder) slots(t *slot.Template, dyn map[int]any) map[string]any {
	out := make(map[string]any, len(t.Kinds))
	for i, k := range t.Kinds {
		out[strconv.Itoa(i)] = e.value(k, attrName(t, i), dyn[i])
	}
	return out
}

func (e *encoder) scope(r *slot.Rendered) map[string]any {
	out := e.slots(&r.Template, r.Dynamic)
	out["t"] = e.tpl(&r.Template)
	return out
}

func attrName(t *slot.Template, i int) string {
	if i < len(t.Names) {
		return t.Names[i]
	}
	return ""
}

// value encodes slot value v. An Attr value goes through slot.SafeAttr, as
// it does in the dead render.
func (e *encoder) value(k slot.SlotKind, name string, v any) any {
	switch k {
	case slot.Text:
		s, _ := v.(string)
		return s
	case slot.Attr:
		v = slot.SafeAttr(name, v)
		if b, ok := v.(bool); ok {
			return b
		}
		if s, ok := v.(string); ok {
			return s
		}
		return false
	case slot.Block, slot.Component:
		if r, ok := v.(*slot.Rendered); ok && r != nil {
			return e.scope(r)
		}
		return nil
	case slot.List:
		l, _ := v.(*slot.Keyed)
		return e.list(l)
	}
	return nil
}

func (e *encoder) list(l *slot.Keyed) map[string]any {
	if l == nil {
		return map[string]any{"kc": 0}
	}
	k := make(map[string]any, len(l.Items))
	for i, it := range l.Items {
		row := e.slots(&l.Template, it.Dynamic)
		row["kn"] = 1
		k[strconv.Itoa(i)] = row
	}
	return map[string]any{"t": e.tpl(&l.Template), "kc": len(l.Items), "k": k}
}

// diff returns the payload that turns prev into next on the client.
func (e *encoder) diff(prev, next *slot.Rendered) map[string]any {
	var d map[string]any
	if prev.Fingerprint != next.Fingerprint {
		d = e.slots(&next.Template, next.Dynamic)
		d["fp"] = e.tpl(&next.Template)
	} else {
		d = e.diffSlots(&next.Template, prev.Dynamic, next.Dynamic)
	}
	if sig := signalPatch(prev.Signals, next.Signals); len(sig) > 0 {
		d["sig"] = sig
	}
	e.flush(d)
	return d
}

func (e *encoder) diffSlots(t *slot.Template, prev, next map[int]any) map[string]any {
	out := map[string]any{}
	for i, k := range t.Kinds {
		nv, ok := next[i]
		if !ok {
			continue
		}
		if v, changed := e.diffValue(k, attrName(t, i), prev[i], nv); changed {
			out[strconv.Itoa(i)] = v
		}
	}
	return out
}

func (e *encoder) diffValue(k slot.SlotKind, name string, pv, nv any) (any, bool) {
	switch k {
	case slot.Text, slot.Attr:
		if pv == nv {
			return nil, false
		}
		return e.value(k, name, nv), true
	case slot.Block, slot.Component:
		pr, _ := pv.(*slot.Rendered)
		nr, _ := nv.(*slot.Rendered)
		switch {
		case nr == nil:
			return nil, pr != nil
		case pr == nil || pr.Fingerprint != nr.Fingerprint:
			return e.scope(nr), true
		}
		d := e.diffSlots(&nr.Template, pr.Dynamic, nr.Dynamic)
		return d, len(d) > 0
	case slot.List:
		pl, _ := pv.(*slot.Keyed)
		nl, _ := nv.(*slot.Keyed)
		return e.diffList(pl, nl)
	}
	return nil, false
}

func (e *encoder) diffList(pl, nl *slot.Keyed) (any, bool) {
	if nl == nil {
		if pl == nil {
			return nil, false
		}
		nl = &slot.Keyed{Template: pl.Template}
	}
	if pl == nil || pl.Fingerprint != nl.Fingerprint {
		return e.list(nl), true
	}
	old := make(map[string]int, len(pl.Items))
	for j := len(pl.Items) - 1; j >= 0; j-- {
		old[pl.Items[j].Key] = j
	}
	k := map[string]any{}
	added := false
	for i, it := range nl.Items {
		j, ok := old[it.Key]
		if !ok {
			row := e.slots(&nl.Template, it.Dynamic)
			row["kn"] = 1
			k[strconv.Itoa(i)] = row
			added = true
			continue
		}
		delete(old, it.Key)
		row := e.diffSlots(&nl.Template, pl.Items[j].Dynamic, it.Dynamic)
		if j != i {
			row["km"] = j
		}
		if len(row) > 0 {
			k[strconv.Itoa(i)] = row
		}
	}
	if len(k) == 0 && len(pl.Items) == len(nl.Items) {
		return nil, false
	}
	out := map[string]any{"kc": len(nl.Items)}
	if len(k) > 0 {
		out["k"] = k
	}
	if added {
		out["kt"] = e.tpl(&nl.Template)
	}
	return out, true
}

// signalPatch returns the signals whose value changed from prev to next;
// a signal missing from next is sent as null.
func signalPatch(prev, next map[int]any) map[string]any {
	out := map[string]any{}
	for id, v := range next {
		if p, ok := prev[id]; ok && sameJSON(p, v) {
			continue
		}
		out[strconv.Itoa(id)] = v
	}
	for id := range prev {
		if _, ok := next[id]; !ok {
			out[strconv.Itoa(id)] = nil
		}
	}
	return out
}

func sameJSON(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}
