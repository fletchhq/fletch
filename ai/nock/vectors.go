package ainock

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/schema"
)

// VectorTable declares ai_vectors for embeddings of dim values: pgvector
// vector(dim) with an HNSW cosine index on Postgres, a BLOB of float32s on
// SQLite. A schema.go read by `fletch db generate` must spell it out with a
// literal dimension; VectorSQL returns the same DDL directly.
func VectorTable(dim int) *schema.TableDef {
	return schema.Table("ai_vectors",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Col("ns").Text().NotNull(),
		schema.Col("doc_id").Text().NotNull(),
		schema.Col("embedding").Vector(dim).NotNull(),
		schema.Col("content").Text().NotNull(),
		schema.Col("meta").JSONB(),
	).Unique("ns", "doc_id").IndexUsing("ai_vectors_embedding_idx", "hnsw", "vector_cosine_ops", "embedding")
}

// VectorSQL returns the DDL that creates VectorTable(dim) in an empty
// database of dialect d, and the DDL that drops it.
func VectorSQL(d nock.Dialect, dim int) (up, down string, err error) {
	next := &diff.Schema{Tables: []schema.TableSpec{VectorTable(dim).Spec()}}
	if err := next.Validate(); err != nil {
		return "", "", err
	}
	res, err := diff.Generate(&diff.Schema{}, next, diff.Options{Dialect: diff.Dialect(d)})
	if err != nil {
		return "", "", err
	}
	return res.Up, res.Down, nil
}

// CreateVectorTable creates VectorTable(dim) in db. On Postgres the
// pgvector extension must be installable.
func CreateVectorTable(ctx context.Context, db nock.Executor, dim int) error {
	up, _, err := VectorSQL(db.Dialect(), dim)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, up)
	return err
}

// VectorStore is an ai.VectorStore on the ai_vectors table. Postgres
// searches with pgvector's HNSW index; SQLite scans the namespace and
// ranks by exact cosine similarity in Go, which suits up to about 100k
// vectors per namespace. It is safe for concurrent use.
type VectorStore struct {
	db  nock.DB
	dim int
}

var _ ai.VectorStore = (*VectorStore)(nil)

// Vectors returns a VectorStore on db for vectors of dim values. The table
// must exist (CreateVectorTable).
func Vectors(db nock.DB, dim int) *VectorStore { return &VectorStore{db: db, dim: dim} }

func (s *VectorStore) check(v []float32) error {
	if len(v) != s.dim {
		return fmt.Errorf("ainock: vector has %d values, the store holds %d", len(v), s.dim)
	}
	return nil
}

// encodeVector is the SQL value of v: pgvector's text form on Postgres,
// little-endian float32s on SQLite.
func encodeVector(d nock.Dialect, v []float32) any {
	if d == nock.Postgres {
		var b strings.Builder
		b.WriteByte('[')
		for i, x := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.FormatFloat(float64(x), 'g', -1, 32))
		}
		b.WriteByte(']')
		return b.String()
	}
	out := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(x))
	}
	return out
}

func decodeBlob(b []byte) ([]float32, error) {
	if len(b)%4 != 0 {
		return nil, fmt.Errorf("ainock: vector blob of %d bytes", len(b))
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v, nil
}

// cosine is the cosine similarity of a and b, 0 when either is zero.
func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		na += x * x
		nb += y * y
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

// Upsert implements ai.VectorStore.
func (s *VectorStore) Upsert(ctx context.Context, ns string, docs ...ai.VectorDoc) error {
	for _, d := range docs {
		if d.ID == "" {
			return errors.New("ainock: VectorDoc needs an ID")
		}
		if err := s.check(d.Vector); err != nil {
			return err
		}
	}
	return nock.Tx(ctx, s.db, func(tx nock.Executor) error {
		for _, d := range docs {
			var meta any
			if len(d.Meta) > 0 {
				b, err := json.Marshal(d.Meta)
				if err != nil {
					return err
				}
				meta = string(b)
			}
			_, err := exec(ctx, tx, `INSERT INTO ai_vectors (ns, doc_id, embedding, content, meta) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (ns, doc_id) DO UPDATE SET embedding = excluded.embedding, content = excluded.content, meta = excluded.meta`,
				ns, d.ID, encodeVector(tx.Dialect(), d.Vector), d.Text, meta)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Delete implements ai.VectorStore.
func (s *VectorStore) Delete(ctx context.Context, ns string, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{ns}
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := exec(ctx, s.db, `DELETE FROM ai_vectors WHERE ns = ? AND doc_id IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")+`)`, args...)
	return err
}

// postgresQuery is the nearest-neighbour query: ordered by pgvector's
// cosine distance <=>, so the HNSW index serves it, with filters on the
// JSONB meta.
func postgresQuery(ns string, v []float32, k int, f []ai.Filter) (string, []any) {
	vec := encodeVector(nock.Postgres, v)
	q := `SELECT doc_id, content, meta, 1 - (embedding <=> CAST(? AS vector)) AS score FROM ai_vectors WHERE ns = ?`
	args := []any{vec, ns}
	for _, x := range f {
		q += ` AND meta ->> ? = ?`
		args = append(args, x.Key, x.Value)
	}
	q += ` ORDER BY embedding <=> CAST(? AS vector) LIMIT ?`
	return q, append(args, vec, k)
}

func matches(meta map[string]string, f []ai.Filter) bool {
	for _, x := range f {
		if v, ok := meta[x.Key]; !ok || v != x.Value {
			return false
		}
	}
	return true
}

// Query implements ai.VectorStore. Hits carry no Vector.
func (s *VectorStore) Query(ctx context.Context, ns string, v []float32, k int, f ...ai.Filter) ([]ai.VectorHit, error) {
	if err := s.check(v); err != nil {
		return nil, err
	}
	if k <= 0 {
		return nil, nil
	}
	pg := s.db.Dialect() == nock.Postgres
	var rows *sql.Rows
	var err error
	if pg {
		q, args := postgresQuery(ns, v, k, f)
		rows, err = queryRows(ctx, s.db, q, args...)
	} else {
		rows, err = queryRows(ctx, s.db, `SELECT doc_id, content, meta, embedding FROM ai_vectors WHERE ns = ?`, ns)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []ai.VectorHit
	for rows.Next() {
		var h ai.VectorHit
		var meta []byte
		if pg {
			if err := rows.Scan(&h.ID, &h.Text, &meta, &h.Score); err != nil {
				return nil, err
			}
		} else {
			var blob []byte
			if err := rows.Scan(&h.ID, &h.Text, &meta, &blob); err != nil {
				return nil, err
			}
			stored, err := decodeBlob(blob)
			if err != nil {
				return nil, err
			}
			if len(stored) != len(v) {
				return nil, fmt.Errorf("ainock: stored vector %s has %d values, the query %d", h.ID, len(stored), len(v))
			}
			h.Score = cosine(v, stored)
		}
		if len(meta) > 0 {
			if err := json.Unmarshal(meta, &h.Meta); err != nil {
				return nil, err
			}
		}
		if !pg && !matches(h.Meta, f) {
			continue
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !pg {
		slices.SortStableFunc(hits, func(a, b ai.VectorHit) int {
			return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.ID, b.ID))
		})
		hits = hits[:min(k, len(hits))]
	}
	return hits, nil
}
