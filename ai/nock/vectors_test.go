package ainock_test

import (
	"context"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
	ainock "github.com/fletchhq/fletch/ai/nock"
	"github.com/fletchhq/fletch/nock"
)

func TestVectorSQL(t *testing.T) {
	pg, pgDown, err := ainock.VectorSQL(nock.Postgres, 4)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"CREATE EXTENSION IF NOT EXISTS vector;",
		`"embedding" vector(4) NOT NULL`,
		`CREATE INDEX "ai_vectors_embedding_idx" ON "ai_vectors" USING hnsw ("embedding" vector_cosine_ops);`,
		`CREATE UNIQUE INDEX "ai_vectors_ns_doc_id_key" ON "ai_vectors" ("ns", "doc_id");`,
	} {
		if !strings.Contains(pg, want) {
			t.Errorf("postgres DDL lacks %s:\n%s", want, pg)
		}
	}
	if !strings.Contains(pgDown, `DROP TABLE "ai_vectors";`) || strings.Contains(pgDown, "EXTENSION") {
		t.Errorf("postgres down:\n%s", pgDown)
	}
	lite, _, err := ainock.VectorSQL(nock.SQLite, 4)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lite, `"embedding" BLOB NOT NULL`) || strings.Contains(lite, "hnsw") || strings.Contains(lite, "EXTENSION") {
		t.Errorf("sqlite DDL:\n%s", lite)
	}
	if _, _, err := ainock.VectorSQL(nock.SQLite, 0); err == nil {
		t.Error("dimension 0 accepted")
	}
}

// vectorBackends is SQLite, always, and Postgres with pgvector when
// FLETCH_TEST_POSTGRES_URL is set and the extension is installed.
func vectorBackends(t *testing.T) []backend {
	t.Helper()
	var out []backend
	for _, b := range backends(t) {
		err := ainock.CreateVectorTable(context.Background(), b.open(t), 3)
		if err != nil && b.name == "postgres" && strings.Contains(err.Error(), "vector") {
			t.Logf("postgres: pgvector is not installed, skipping: %v", err)
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", b.name, err)
		}
		out = append(out, b)
	}
	return out
}

func ids(hits []ai.VectorHit) string {
	s := make([]string, len(hits))
	for i, h := range hits {
		s[i] = h.ID
	}
	return strings.Join(s, ",")
}

func TestVectorStore(t *testing.T) {
	for _, b := range vectorBackends(t) {
		t.Run(b.name, func(t *testing.T) {
			ctx := context.Background()
			vs := ainock.Vectors(b.open(t), 3)
			err := vs.Upsert(ctx, "docs",
				ai.VectorDoc{ID: "east", Vector: []float32{1, 0, 0}, Text: "east", Meta: map[string]string{"lang": "en"}},
				ai.VectorDoc{ID: "north", Vector: []float32{0, 1, 0}, Text: "north", Meta: map[string]string{"lang": "de"}},
				ai.VectorDoc{ID: "northeast", Vector: []float32{1, 1, 0}, Text: "northeast", Meta: map[string]string{"lang": "en"}},
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := vs.Upsert(ctx, "other", ai.VectorDoc{ID: "east", Vector: []float32{1, 0, 0}, Text: "elsewhere"}); err != nil {
				t.Fatal(err)
			}

			hits, err := vs.Query(ctx, "docs", []float32{0.9, 0.1, 0}, 2)
			if err != nil {
				t.Fatal(err)
			}
			if ids(hits) != "east,northeast" || hits[0].Text != "east" || hits[0].Meta["lang"] != "en" || hits[0].Score < 0.99 || hits[1].Score > hits[0].Score {
				t.Fatalf("hits = %+v", hits)
			}
			hits, err = vs.Query(ctx, "docs", []float32{0, 1, 0}, 5, ai.Filter{Key: "lang", Value: "en"})
			if err != nil || ids(hits) != "northeast,east" {
				t.Fatalf("filtered hits = %+v (%v)", hits, err)
			}

			if err := vs.Upsert(ctx, "docs", ai.VectorDoc{ID: "east", Vector: []float32{0, 0, 1}, Text: "up"}); err != nil {
				t.Fatal(err)
			}
			hits, _ = vs.Query(ctx, "docs", []float32{0, 0, 1}, 1)
			if ids(hits) != "east" || hits[0].Text != "up" || hits[0].Meta != nil {
				t.Errorf("after upsert = %+v", hits)
			}

			if err := vs.Delete(ctx, "docs", "east", "missing"); err != nil {
				t.Fatal(err)
			}
			hits, _ = vs.Query(ctx, "docs", []float32{1, 0, 0}, 10)
			if ids(hits) != "northeast,north" {
				t.Errorf("after delete = %s", ids(hits))
			}
			if hits, _ := vs.Query(ctx, "other", []float32{1, 0, 0}, 10); ids(hits) != "east" {
				t.Errorf("other namespace = %s", ids(hits))
			}

			if _, err := vs.Query(ctx, "docs", []float32{1, 0}, 1); err == nil {
				t.Error("query with the wrong dimension accepted")
			}
			if err := vs.Upsert(ctx, "docs", ai.VectorDoc{ID: "x", Vector: []float32{1}}); err == nil {
				t.Error("upsert with the wrong dimension accepted")
			}
			if err := vs.Upsert(ctx, "docs", ai.VectorDoc{Vector: []float32{1, 0, 0}}); err == nil {
				t.Error("upsert without an ID accepted")
			}
		})
	}
}

func TestSimilaritySearchOnSQLite(t *testing.T) {
	ctx := context.Background()
	db := openSQLite(t, t.TempDir()+"/v.db")
	t.Cleanup(func() { _ = db.Close() })
	if err := ainock.CreateVectorTable(ctx, db, 2); err != nil {
		t.Fatal(err)
	}
	vs := ainock.Vectors(db, 2)
	_ = vs.Upsert(ctx, "kb", ai.VectorDoc{ID: "refunds", Vector: []float32{1, 0}, Text: "Refunds within 30 days."}, ai.VectorDoc{ID: "shipping", Vector: []float32{0, 1}, Text: "Ships in 2 days."})
	out, err := ai.SimilaritySearch(vs, embedFunc(func(string) []float32 { return []float32{0.8, 0.2} }), "kb", 1).Call(ctx, []byte(`{"query":"refund"}`))
	if err != nil || !strings.Contains(string(out), "Refunds within 30 days.") || strings.Contains(string(out), "Ships") {
		t.Fatalf("out = %s (%v)", out, err)
	}
}

type embedFunc func(string) []float32

func (f embedFunc) Embed(_ context.Context, in []string, _ ...ai.EmbedOption) (ai.Embeddings, error) {
	out := ai.Embeddings{}
	for _, s := range in {
		out.Vectors = append(out.Vectors, f(s))
	}
	return out, nil
}
