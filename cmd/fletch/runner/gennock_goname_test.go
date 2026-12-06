package runner

import (
	"os"
	"strings"
	"testing"
)

func TestGenReportsCollisionInAnotherFileAndHonorsGoName(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"go.mod":                   "module example.com/app\n\ngo 1.27\n",
		"modules/homes/schema.go":  tableSchema("homes", "nearby_homes"),
		"modules/homes/service.go": "package homes\n\nfunc NearbyHomes(lat, lng float64) []string { return nil }\n",
	})
	_, errOut, code := runCLI(t, "gen")
	if code != 1 {
		t.Fatalf("gen with a collision: exit %d %s", code, errOut)
	}
	for _, want := range []string{
		"collides with NearbyHomes declared in service.go",
		`.GoName("NearbyHomesTbl")`,
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
	if fileExists("modules/homes/schema_gen.go") {
		t.Fatal("gen wrote schema_gen.go despite the collision")
	}

	writeFiles(t, map[string]string{
		"modules/homes/schema.go": strings.Replace(tableSchema("homes", "nearby_homes"), "PrimaryKey()),", `PrimaryKey()).GoName("NearbyHomesTable").IndexNamed("nearby_homes_id_index", "id"),`, 1),
	})
	out, errOut, code := runCLI(t, "gen")
	if code != 0 {
		t.Fatalf("gen with GoName: exit %d %s %s", code, out, errOut)
	}
	b, _ := os.ReadFile("modules/homes/schema_gen.go")
	for _, want := range []string{"var NearbyHomesTable = NearbyHomesTableTable{", "type NearbyHomesTableRow struct", `return "nearby_homes"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("schema_gen.go lacks %q:\n%s", want, b)
		}
	}
	if out, errOut, code := runCLI(t, "gen"); code != 0 || strings.Contains(out, "wrote") {
		t.Fatalf("second gen: exit %d %q %s", code, out, errOut)
	}
}
