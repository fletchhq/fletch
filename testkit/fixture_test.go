package testkit_test

import (
	"context"
	"strconv"

	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/pubsub"
)

// board is written in the shape crest gen emits: a counter, a keyed list,
// a form, a signal, and a pub/sub subscription.
type board struct {
	Count int
	Notes []*note
	Msg   string
	Open  live.Local[bool]
	next  int
	topic pubsub.TypedTopic[string]
}

type note struct {
	ID    int
	Title string
	Done  bool
}

func tpl(statics []string, kinds []slot.SlotKind, names []string) slot.Template {
	return slot.Template{Fingerprint: slot.Fingerprint(statics, kinds, names), Statics: statics, Kinds: kinds, Names: names}
}

var (
	rowTpl = tpl(
		[]string{`<li data-fa="0:class 1:data-f-click"`, ``, `><!--f2-->`, `<!--/f2--></li>`},
		[]slot.SlotKind{slot.Attr, slot.Attr, slot.Text}, []string{"class", "data-f-click", ""})
	rootTpl = tpl([]string{
		`<main><h1>Count: <!--f0-->`,
		`<!--/f0--></h1><ul><!--f1-->`,
		`<!--/f1--></ul><p class="msg"><!--f2-->`,
		`<!--/f2--></p><button id="inc" class="btn primary" data-f-click="h0">Plus</button>` +
			`<form id="new" data-f-submit="h1"><input name="title"></form>` +
			`<button data-f-click="h2">Open sesame</button><button data-f-click="h3">Drop first</button>` +
			`<div data-fa="3:hidden"`,
		`>panel</div></main>`,
	}, []slot.SlotKind{slot.Text, slot.List, slot.Text, slot.Attr}, []string{"", "", "", "hidden"})
)

func (b *board) Mount(c *live.Ctx) error {
	b.Notes = []*note{{ID: 1, Title: "Write ADR"}, {ID: 2, Title: "Ship runtime"}, {ID: 3, Title: "Bench router"}}
	b.next = 4
	return live.Subscribe(c, b.topic, func(c *live.Ctx, msg string) error {
		b.Msg = msg
		return nil
	})
}

func (b *board) RenderSlots(t *slot.Track) slot.Rendered {
	h := map[string]slot.Handler{
		"h0": func(ctx context.Context) error { b.Count++; return nil },
		"h1": func(ctx context.Context) error {
			title := slot.Form(ctx).Get("title")
			if title == "" {
				return &slot.FieldError{Field: "title", Msg: "is required"}
			}
			b.Notes = append(b.Notes, &note{ID: b.next, Title: title})
			b.next++
			return nil
		},
		"h2": func(ctx context.Context) error { b.Open.Set(true); return nil },
		"h3": func(ctx context.Context) error { b.Notes = b.Notes[1:]; return nil },
	}
	l := &slot.Keyed{Template: rowTpl}
	for _, n := range b.Notes {
		pre := "1.k" + strconv.Itoa(n.ID) + "."
		class := ""
		if n.Done {
			class = "done"
		}
		l.Items = append(l.Items, slot.Item{Key: strconv.Itoa(n.ID), Dynamic: map[int]any{0: class, 1: pre + "h0", 2: n.Title}})
		h[pre+"h0"] = func(ctx context.Context) error { n.Done = !n.Done; return nil }
	}
	return slot.Rendered{
		Template: rootTpl,
		Dynamic:  map[int]any{0: strconv.Itoa(b.Count), 1: l, 2: b.Msg, 3: !b.Open.Get()},
		Signals:  map[int]any{0: b.Open.Get()},
		Handlers: h,
	}
}
