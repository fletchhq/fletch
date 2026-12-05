package ainock

import (
	"math"
	"reflect"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/nock"
)

func TestPostgresVectorQuery(t *testing.T) {
	q, args := postgresQuery("kb", []float32{0.5, -1, 2e-7}, 4, []ai.Filter{{Key: "lang", Value: "en"}})
	want := `SELECT doc_id, content, meta, 1 - (embedding <=> CAST(? AS vector)) AS score FROM ai_vectors WHERE ns = ? AND meta ->> ? = ? ORDER BY embedding <=> CAST(? AS vector) LIMIT ?`
	if q != want {
		t.Errorf("query = %s", q)
	}
	vec := "[0.5,-1,2e-07]"
	if !reflect.DeepEqual(args, []any{vec, "kb", "lang", "en", vec, 4}) {
		t.Errorf("args = %#v", args)
	}
	sqlText, _, err := nock.Raw(q, args...).ToSQL(nock.Postgres)
	if err != nil || sqlText != `SELECT doc_id, content, meta, 1 - (embedding <=> CAST($1 AS vector)) AS score FROM ai_vectors WHERE ns = $2 AND meta ->> $3 = $4 ORDER BY embedding <=> CAST($5 AS vector) LIMIT $6` {
		t.Errorf("postgres SQL = %s (%v)", sqlText, err)
	}
}

func TestVectorBlobAndCosine(t *testing.T) {
	v := []float32{1.5, -2, float32(math.Inf(1)), 0}
	got, err := decodeBlob(encodeVector(nock.SQLite, v).([]byte))
	if err != nil || !reflect.DeepEqual(got, v) {
		t.Errorf("round trip = %v (%v)", got, err)
	}
	if _, err := decodeBlob([]byte{1, 2, 3}); err == nil {
		t.Error("short blob accepted")
	}
	if c := cosine([]float32{1, 0}, []float32{0, 0}); c != 0 {
		t.Errorf("cosine with zero = %v", c)
	}
	if c := cosine([]float32{1, 1}, []float32{-1, -1}); math.Abs(c+1) > 1e-9 {
		t.Errorf("opposite cosine = %v", c)
	}
}
