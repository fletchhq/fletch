package slot

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"testing"
)

type child struct{ seen string }

func (c *child) RenderSlots(t *Track) Rendered {
	c.seen = t.Prefix()
	return Rendered{Handlers: map[string]Handler{t.Prefix() + "h0": nil}}
}

func TestRenderComponentQualifiesHandlers(t *testing.T) {
	parent := NewTrack(context.Background())
	c := &child{}
	r := RenderComponent(parent, "4.k9.2.", c)
	if c.seen != "4.k9.2." {
		t.Fatalf("child prefix = %q", c.seen)
	}
	if _, ok := r.Handlers["4.k9.2.h0"]; !ok {
		t.Fatalf("handlers = %v", r.Handlers)
	}
	if RenderComponent(parent, "1.", nil) != nil {
		t.Fatal("nil component must render nothing")
	}
}

func TestFragment(t *testing.T) {
	f := Fragment{
		Plain: func(ctx context.Context, w io.Writer) error { _, err := io.WriteString(w, "plain"); return err },
		Live:  func(t *Track) Rendered { return Rendered{Template: Template{Statics: []string{t.Prefix()}}} },
	}
	r := RenderComponent(NewTrack(context.Background()), "3.", f)
	if r.Statics[0] != "3." {
		t.Fatalf("fragment rendered through Plain, not Live: %+v", r)
	}
}

type formCtx struct {
	context.Context
	form url.Values
}

func (c formCtx) FormValues() url.Values { return c.form }

func TestForm(t *testing.T) {
	ctx := context.Background()
	if f := Form(ctx); f == nil || len(f) != 0 {
		t.Fatalf("no form: %v", f)
	}
	if Form(WithForm(ctx, url.Values{"a": {"1"}})).Get("a") != "1" {
		t.Fatal("WithForm")
	}
	if Form(formCtx{ctx, url.Values{"b": {"2"}}}).Get("b") != "2" {
		t.Fatal("FormCarrier")
	}
}

func TestSignalJSON(t *testing.T) {
	var s Local[[]string]
	if err := json.Unmarshal([]byte(`["a","b"]`), &s); err != nil || len(s.Get()) != 2 {
		t.Fatalf("unmarshal: %v %v", err, s.Get())
	}
	var sh Shared[int]
	sh.Set(3)
	if b, _ := json.Marshal(sh); string(b) != "3" {
		t.Fatalf("marshal = %s", b)
	}
}
