package diff_test

import (
	"strings"
	"testing"

	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/schema"
)

const docsSrc = `package docs

import "github.com/fletchhq/fletch/nock/schema"

const dim = 3

var Tables = []*schema.TableDef{
	schema.Table("docs",
		schema.Col("id").Text().PrimaryKey(),
		schema.Col("embedding").Vector(dim).NotNull(),
	).IndexUsing("docs_embedding_idx", "hnsw", "vector_cosine_ops", "embedding").Index("id"),
	schema.Table("chunks",
		schema.Col("id").Text().PrimaryKey(),
		schema.Col("embedding").Vector(3),
	),
}
`

func TestVectorColumnsAndIndexUsing(t *testing.T) {
	s := parse(t, map[string]string{"modules/docs/schema.go": docsSrc})
	docs, _ := s.Table("docs")
	if c, _ := docs.Column("embedding"); c.Type != (schema.Type{Kind: schema.KindVector, VectorDim: 3}) {
		t.Fatalf("embedding type = %+v", c.Type)
	}

	pg, err := diff.Generate(nil, s, diff.Options{Dialect: diff.Postgres})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(pg.Up, "CREATE EXTENSION IF NOT EXISTS vector;"); n != 1 || !strings.HasPrefix(pg.Up, "CREATE EXTENSION") {
		t.Errorf("postgres up has %d CREATE EXTENSION, want one first:\n%s", n, pg.Up)
	}
	for _, want := range []string{
		`"embedding" vector(3) NOT NULL`,
		`CREATE INDEX "docs_embedding_idx" ON "docs" USING hnsw ("embedding" vector_cosine_ops);`,
		`CREATE INDEX "docs_id_idx" ON "docs" ("id");`,
	} {
		if !strings.Contains(pg.Up, want) {
			t.Errorf("postgres up lacks %s:\n%s", want, pg.Up)
		}
	}
	if strings.Contains(pg.Down, "EXTENSION") {
		t.Errorf("postgres down drops the extension:\n%s", pg.Down)
	}

	lite, err := diff.Generate(nil, s, diff.Options{Dialect: diff.SQLite})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(lite.Up, "EXTENSION") || strings.Contains(lite.Up, "USING") || strings.Contains(lite.Up, "docs_embedding_idx") {
		t.Errorf("sqlite up has Postgres-only SQL:\n%s", lite.Up)
	}
	if !strings.Contains(lite.Up, `"embedding" BLOB NOT NULL`) || !strings.Contains(lite.Up, `CREATE INDEX "docs_id_idx"`) {
		t.Errorf("sqlite up:\n%s", lite.Up)
	}

	// Adding an IndexUsing index later is a no-op on SQLite and a plain
	// CREATE INDEX on Postgres, without a second CREATE EXTENSION.
	next := parse(t, map[string]string{"modules/docs/schema.go": strings.Replace(docsSrc,
		`schema.Col("embedding").Vector(3),
	),`, `schema.Col("embedding").Vector(3),
	).IndexUsing("chunks_embedding_idx", "ivfflat", "vector_l2_ops", "embedding"),`, 1)})
	again, err := diff.Generate(s, next, diff.Options{Dialect: diff.SQLite})
	if err != nil || !again.Empty() {
		t.Errorf("sqlite: %v, changes %+v", err, again.Changes)
	}
	pg2, err := diff.Generate(s, next, diff.Options{Dialect: diff.Postgres})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(pg2.Up) != `CREATE INDEX "chunks_embedding_idx" ON "chunks" USING ivfflat ("embedding" vector_l2_ops);` {
		t.Errorf("postgres up = %q", pg2.Up)
	}
	if strings.TrimSpace(pg2.Down) != `DROP INDEX "chunks_embedding_idx";` {
		t.Errorf("postgres down = %q", pg2.Down)
	}
}

func TestVectorValidation(t *testing.T) {
	for name, tables := range map[string][]*schema.TableDef{
		"zero dim":       {schema.Table("t", schema.Col("v").Vector(0))},
		"bad method":     {schema.Table("t", schema.Col("v").Vector(3)).IndexUsing("t_v_idx", "hnsw; DROP", "", "v")},
		"opclass alone":  {schema.Table("t", schema.Col("v").Vector(3)).IndexUsing("t_v_idx", "", "vector_cosine_ops", "v")},
		"bad opclass":    {schema.Table("t", schema.Col("v").Vector(3)).IndexUsing("t_v_idx", "hnsw", "Ops)", "v")},
		"unknown column": {schema.Table("t", schema.Col("v").Vector(3)).IndexUsing("t_v_idx", "hnsw", "", "w")},
	} {
		s := &diff.Schema{}
		for _, td := range tables {
			s.Tables = append(s.Tables, td.Spec())
		}
		if s.Validate() == nil {
			t.Errorf("%s: Validate passed", name)
		}
	}
}
