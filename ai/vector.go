package ai

import (
	"context"
	"errors"
	"fmt"
)

// VectorDoc is one embedded document in a VectorStore namespace.
type VectorDoc struct {
	ID     string
	Vector []float32
	// Text is the content the vector was embedded from.
	Text string
	Meta map[string]string
}

// VectorHit is a VectorDoc returned by a query, with its cosine similarity
// to the query vector: 1 is the same direction, -1 the opposite.
type VectorHit struct {
	VectorDoc
	Score float64
}

// Filter keeps the documents whose Meta[Key] is Value.
type Filter struct {
	Key, Value string
}

// VectorStore stores embeddings by namespace and finds the nearest ones.
// Implementations must be safe for concurrent use.
type VectorStore interface {
	// Upsert inserts docs, replacing any with the same ID in ns.
	Upsert(ctx context.Context, ns string, docs ...VectorDoc) error
	// Query returns the k documents of ns closest to v by cosine
	// similarity, best first, among those that match every filter.
	Query(ctx context.Context, ns string, v []float32, k int, f ...Filter) ([]VectorHit, error)
	// Delete removes ids from ns. Unknown ids are ignored.
	Delete(ctx context.Context, ns string, ids ...string) error
}

// SimilaritySearchName is the name of the SimilaritySearch tool.
const SimilaritySearchName = "similarity_search"

type similarityIn struct {
	Query string `json:"query" desc:"What to look for, in natural language" validate:"required,min=1"`
}

// SimilarDoc is one result of the SimilaritySearch tool.
type SimilarDoc struct {
	ID    string            `json:"id"`
	Text  string            `json:"text"`
	Score float64           `json:"score"`
	Meta  map[string]string `json:"meta,omitempty"`
}

type similarityOut struct {
	Results []SimilarDoc `json:"results"`
}

// SimilaritySearch returns a read-only tool that embeds the model's query
// with e and returns the k closest documents of namespace ns in store.
func SimilaritySearch(store VectorStore, e Embedder, ns string, k int) Tool {
	return NewTool(SimilaritySearchName, "Search the knowledge base for the passages most similar to a query.",
		func(ctx context.Context, in similarityIn) (similarityOut, error) {
			if store == nil || e == nil {
				return similarityOut{}, errors.New("ai: SimilaritySearch needs a VectorStore and an Embedder")
			}
			emb, err := e.Embed(ctx, []string{in.Query})
			if err != nil {
				return similarityOut{}, err
			}
			if len(emb.Vectors) != 1 {
				return similarityOut{}, fmt.Errorf("ai: SimilaritySearch: %d embeddings for one query", len(emb.Vectors))
			}
			hits, err := store.Query(ctx, ns, emb.Vectors[0], k)
			if err != nil {
				return similarityOut{}, err
			}
			out := similarityOut{Results: make([]SimilarDoc, len(hits))}
			for i, h := range hits {
				out.Results[i] = SimilarDoc{ID: h.ID, Text: h.Text, Score: h.Score, Meta: h.Meta}
			}
			return out, nil
		}, ReadOnly())
}
