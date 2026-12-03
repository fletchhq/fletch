package gen_test

import (
	"strings"
	"testing"

	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/gen"
	"github.com/fletchhq/fletch/nock/schema"
)

func TestGoNameSetsGeneratedPrefix(t *testing.T) {
	homes := schema.Table("nearby_homes", schema.Col("id").BigInt().PrimaryKey(), schema.Col("label").Text().NotNull()).GoName("NearbyHomeRecords")
	photos := schema.Table("photos", schema.Col("id").BigInt().PrimaryKey(), schema.Col("home_id").BigInt().NotNull().References("nearby_homes.id"))
	s := schemaOf([]diff.Module{{
		Dir: "modules/homes", Package: "homes",
		Declared:   []string{"Tables", "NearbyHomes"},
		DeclaredIn: map[string]string{"Tables": "schema.go", "NearbyHomes": "handlers.go"},
	}}, homes, photos)
	s.Tables[0].Module, s.Tables[1].Module = "modules/homes", "modules/homes"
	files, err := gen.Generate(s)
	if err != nil {
		t.Fatal(err)
	}
	src := normalizeSpace(string(files[0].Source))
	for _, want := range []string{
		"type NearbyHomeRecordsRow struct {",
		"type NearbyHomeRecordsNew struct {",
		"type NearbyHomeRecordsPatch struct {",
		"type NearbyHomeRecordsTable struct {",
		`func (NearbyHomeRecordsTable) TableName() string { return "nearby_homes" }`,
		"var NearbyHomeRecords = NearbyHomeRecordsTable{",
		`nock.NewCol[string]("nearby_homes", "label")`,
		"NearbyHomeRecords.Label.Set(n.Label),",
		"Home *NearbyHomeRecordsRow `db:\"-\"`",
		"Photos []PhotosRow `db:\"-\"`",
		"var NearbyHomeRecordsLoadPhotos = nock.HasMany(PhotosHomeRelation,",
		"func(r *NearbyHomeRecordsRow, v []PhotosRow)",
	} {
		if !strings.Contains(src, normalizeSpace(want)) {
			t.Errorf("source lacks %q", want)
		}
	}
	if strings.Contains(src, "NearbyHomesRow") || strings.Contains(src, "var NearbyHomes ") {
		t.Error("the table-derived name was still generated")
	}
}

func TestCollisionWithOtherFileNamesFileAndFix(t *testing.T) {
	s := schemaOf([]diff.Module{{
		Dir: "modules/homes", Package: "homes",
		Declared:   []string{"NearbyHomes"},
		DeclaredIn: map[string]string{"NearbyHomes": "handlers.go"},
	}}, schema.Table("nearby_homes", schema.Col("id").BigInt().PrimaryKey()))
	s.Tables[0].Module = "modules/homes"
	_, err := gen.Generate(s)
	if err == nil {
		t.Fatal("collision accepted")
	}
	for _, want := range []string{
		"generated table descriptor NearbyHomes (table nearby_homes) collides with NearbyHomes declared in handlers.go",
		`schema.Table("nearby_homes", ...).GoName("NearbyHomesTbl")`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v\nwant it to contain %q", err, want)
		}
	}
}

func TestGoNamesCollidingWithEachOther(t *testing.T) {
	s := schemaOf([]diff.Module{{Dir: "modules/m", Package: "m"}},
		schema.Table("a", schema.Col("id").Int().PrimaryKey()).GoName("Same"),
		schema.Table("b", schema.Col("id").Int().PrimaryKey()).GoName("Same"))
	s.Tables[0].Module, s.Tables[1].Module = "modules/m", "modules/m"
	if _, err := gen.Generate(s); err == nil || !strings.Contains(err.Error(), "collides with generated table descriptor") {
		t.Fatalf("err = %v", err)
	}
}
