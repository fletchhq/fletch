package ai_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/fletchhq/fletch/ai"
)

type fakeEmbedder struct{ got []string }

func (f *fakeEmbedder) Embed(_ context.Context, in []string, _ ...ai.EmbedOption) (ai.Embeddings, error) {
	f.got = append(f.got, in...)
	return ai.Embeddings{Vectors: [][]float32{{1, 0}}}, nil
}

type fakeVectors struct {
	ns  string
	v   []float32
	k   int
	err error
}

func (f *fakeVectors) Upsert(context.Context, string, ...ai.VectorDoc) error { return nil }
func (f *fakeVectors) Delete(context.Context, string, ...string) error       { return nil }
func (f *fakeVectors) Query(_ context.Context, ns string, v []float32, k int, _ ...ai.Filter) ([]ai.VectorHit, error) {
	f.ns, f.v, f.k = ns, v, k
	return []ai.VectorHit{{VectorDoc: ai.VectorDoc{ID: "refunds", Text: "Refunds within 30 days.", Meta: map[string]string{"src": "policy.md"}}, Score: 0.9}}, f.err
}

func TestSimilaritySearch(t *testing.T) {
	e, store := &fakeEmbedder{}, &fakeVectors{}
	tool := ai.SimilaritySearch(store, e, "docs", 3)
	if tool.Name() != ai.SimilaritySearchName {
		t.Fatalf("name = %q", tool.Name())
	}
	if ro, ok := tool.(ai.ToolAnnotated); !ok || !ro.ReadOnly() {
		t.Error("SimilaritySearch is not read-only")
	}
	out, err := tool.Call(ctx, json.RawMessage(`{"query":"refund window"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.got, []string{"refund window"}) || store.ns != "docs" || store.k != 3 || !slices.Equal(store.v, []float32{1, 0}) {
		t.Errorf("embedded %v, queried %q %v k=%d", e.got, store.ns, store.v, store.k)
	}
	var res struct {
		Results []ai.SimilarDoc `json:"results"`
	}
	if err := json.Unmarshal(out, &res); err != nil || len(res.Results) != 1 || res.Results[0].ID != "refunds" || res.Results[0].Meta["src"] != "policy.md" {
		t.Errorf("out = %s (%v)", out, err)
	}

	if _, err := tool.Call(ctx, json.RawMessage(`{"query":""}`)); err == nil {
		t.Error("empty query accepted")
	}
	store.err = errors.New("down")
	if _, err := tool.Call(ctx, json.RawMessage(`{"query":"x"}`)); err == nil {
		t.Error("store error swallowed")
	}
}
