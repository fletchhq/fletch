package ax

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSetAdminOrdersPanelsAndNeverEmitsNull(t *testing.T) {
	r := NewRegistry("0.1.0")
	r.SetAdmin([]AdminPanelInspect{
		{ID: "partners", Path: "/partners", Resources: []AdminResourceInspect{{Slug: "orders", Fields: []AdminFieldInspect{{Name: "total"}}, Actions: []AdminActionInspect{{Key: "refund"}}}}},
		{ID: "admin", Path: "/admin"},
	})
	b, err := r.InspectJSON()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), ": null") {
		t.Fatalf("admin section holds null:\n%s", b)
	}
	var rep InspectReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Admin) != 2 || rep.Admin[0].Path != "/admin" || rep.Admin[1].Resources[0].Fields[0].Name != "total" {
		t.Fatalf("admin = %+v", rep.Admin)
	}
	sameJSON(t, mustJSON(t, rep.Admin[1].Resources[0].Actions[0]), `{"key":"refund","label":"","scope":"","mode":"","permission":"","inputs":[],"transactional":false}`)
}

func TestSetAdminCopiesItsInput(t *testing.T) {
	r := NewRegistry("0.1.0")
	in := []AdminPanelInspect{{ID: "admin", Path: "/admin", Permissions: []string{"admin:access"}}}
	r.SetAdmin(in)
	in[0].Permissions[0] = "changed"
	if got := r.Admin()[0].Permissions[0]; got != "admin:access" {
		t.Fatalf("SetAdmin kept the caller's slice: %q", got)
	}
	got := r.Admin()
	got[0].ID = "changed"
	if r.Admin()[0].ID != "admin" {
		t.Fatal("Admin returned the registry's own slice")
	}
	if NewRegistry("0").Admin() != nil || strings.Contains(string(mustJSON(t, NewRegistry("0").Report())), "admin") {
		t.Fatal("a registry without panels reports an admin section")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
