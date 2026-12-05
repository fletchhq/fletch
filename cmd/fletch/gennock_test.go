package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

const sharedSchema = `package database

import "github.com/fletchhq/fletch/nock/schema"

var Tables = []*schema.TableDef{
	schema.Table("settings", schema.Col("key").Text().PrimaryKey(), schema.Col("value").Text()),
}
`

func nockProject(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"go.mod":                    "module example.com/app\n\ngo 1.27\n",
		"modules/billing/schema.go": tableSchema("billing", "invoices"),
		"modules/users/schema.go":   strings.Replace(tableSchema("users", "users"), `PrimaryKey())`, `PrimaryKey(), schema.Col("invoice_id").BigInt().References("invoices.id"))`, 1),
		"database/schema.go":        sharedSchema,
	})
}

func TestGenWritesNockCode(t *testing.T) {
	nockProject(t)
	out, errOut, code := runCLI(t, "gen")
	if code != 0 {
		t.Fatalf("gen: exit %d %s %s", code, out, errOut)
	}
	for _, f := range []string{"modules/billing/schema_gen.go", "modules/users/schema_gen.go", "database/schema/schema_gen.go"} {
		if !fileExists(f) {
			t.Errorf("gen did not write %s (output %q)", f, out)
		}
	}
	b, _ := os.ReadFile("modules/billing/schema_gen.go")
	for _, want := range []string{"package billing", "type InvoicesRow struct", "type InvoicesNew struct", "type InvoicesPatch struct", "Optional[", "func (r *InvoicesRow) ScanRow"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("billing schema_gen.go lacks %q", want)
		}
	}
	if shared, _ := os.ReadFile("database/schema/schema_gen.go"); !strings.Contains(string(shared), "package schema") || !strings.Contains(string(shared), "SettingsRow") {
		t.Errorf("database/schema/schema_gen.go:\n%s", shared)
	}
	before, _ := os.Stat("modules/billing/schema_gen.go")
	time.Sleep(20 * time.Millisecond)
	if out, _, _ := runCLI(t, "gen"); strings.Contains(out, "wrote") {
		t.Errorf("second gen rewrote files: %q", out)
	}
	if after, _ := os.Stat("modules/billing/schema_gen.go"); !after.ModTime().Equal(before.ModTime()) {
		t.Error("an unchanged schema_gen.go was rewritten")
	}
}

func TestGenSkipsNockWithoutSchemaAndReportsBadSchema(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27\n"})
	if out, errOut, code := runCLI(t, "gen"); code != 0 || strings.Contains(out, "schema_gen") {
		t.Fatalf("gen without schemas: exit %d %q %s", code, out, errOut)
	}
	writeFiles(t, map[string]string{"modules/x/schema.go": "package x\n\nimport \"github.com/fletchhq/fletch/nock/schema\"\n\nvar T = schema.Table(\"x\", schema.Col(\"id\").Txt())\n"})
	if _, errOut, code := runCLI(t, "gen"); code != 1 || !strings.Contains(errOut, "Txt") {
		t.Fatalf("gen with a bad schema: exit %d %s", code, errOut)
	}
}

func TestAxInspectModulesSchemaAndOpenAPI(t *testing.T) {
	nockProject(t)
	writeFiles(t, map[string]string{
		"bootstrap/app.go":          "package bootstrap\n\nimport \"example.com/app/modules/billing\"\n\nfunc mount(app interface{ Mount(...any) error }) error { return app.Mount(billing.New()) }\n",
		"modules/billing/module.go": "package billing\n",
		"modules/billing/routes.go": "package billing\n\nimport (\n\t\"net/http\"\n\t\"github.com/fletchhq/fletch/router\"\n)\n\nfunc routes(r *router.Router) {\n\tr.Handle(http.MethodGet, \"/invoices\", nil, router.WithName(\"invoices\"))\n}\n",
		"modules/users/module.go":   "package users\n",
	})

	out, errOut, code := runCLI(t, "ax", "inspect", "modules", "--json")
	if code != 0 {
		t.Fatalf("modules: exit %d %s", code, errOut)
	}
	var mods []moduleReport
	if err := json.Unmarshal([]byte(out), &mods); err != nil || len(mods) != 2 {
		t.Fatalf("modules --json: %v\n%s", err, out)
	}
	billing, users := mods[0], mods[1]
	if billing.Name != "billing" || !billing.Mounted || strings.Join(billing.Tables, ",") != "invoices" ||
		len(billing.Routes) != 1 || billing.Routes[0].Pattern != "/invoices" || billing.Routes[0].Method != "GET" || billing.Routes[0].Name != "invoices" {
		t.Errorf("billing = %+v", billing)
	}
	if users.Mounted || strings.Join(users.Tables, ",") != "users" {
		t.Errorf("users = %+v", users)
	}
	if text, _, _ := runCLI(t, "ax", "inspect", "modules"); !strings.Contains(text, "users (NOT MOUNTED)") || !strings.Contains(text, "GET     /invoices") {
		t.Errorf("text output:\n%s", text)
	}

	out, errOut, code = runCLI(t, "ax", "inspect", "schema", "--json")
	if code != 0 {
		t.Fatalf("schema: exit %d %s", code, errOut)
	}
	var sch schemaResult
	if err := json.Unmarshal([]byte(out), &sch); err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{}
	for _, tb := range sch.Tables {
		owners[tb.Name] = tb.Module
	}
	if owners["invoices"] != "modules/billing" || owners["users"] != "modules/users" || owners["settings"] != "database" || sch.Source != "nock" {
		t.Errorf("owners = %v source %q", owners, sch.Source)
	}
	if sch.Snapshot == nil || sch.Snapshot.InSync || len(sch.Snapshot.Pending) != 3 {
		t.Errorf("snapshot before generate = %+v", sch.Snapshot)
	}
	var users2 schemaTable
	for _, tb := range sch.Tables {
		if tb.Name == "users" {
			users2 = tb
		}
	}
	if len(users2.ForeignKeys) != 1 || users2.ForeignKeys[0].RefTable != "invoices" {
		t.Errorf("users foreign keys = %+v", users2.ForeignKeys)
	}
	runCLI(t, "db", "generate", "init", "--non-interactive")
	out, _, _ = runCLI(t, "ax", "inspect", "schema", "--json")
	if err := json.Unmarshal([]byte(out), &sch); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if sch.Snapshot == nil || !sch.Snapshot.InSync {
		t.Errorf("snapshot after generate = %+v", sch.Snapshot)
	}
	one, _, _ := runCLI(t, "inspect", "schema", "--json", "--args", `{"table":"users"}`)
	if !strings.Contains(one, `"users"`) || strings.Contains(one, `"settings"`) {
		t.Errorf("schema tool for one table:\n%s", one)
	}

	out, errOut, code = runCLI(t, "ax", "inspect", "openapi", "--json")
	var doc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || doc["openapi"] != "3.1.0" || !strings.Contains(out, `"/invoices"`) {
		t.Fatalf("openapi --json: exit %d %s\n%s", code, errOut, out)
	}
	if textOut, errOut, code := runCLI(t, "ax", "inspect", "openapi"); code != 0 || strings.HasPrefix(strings.TrimSpace(textOut), "{") || !strings.Contains(textOut, "openapi 3.1.0") || !strings.Contains(textOut, "/invoices") {
		t.Fatalf("openapi text: exit %d %s\n%s", code, errOut, textOut)
	}
	if _, _, code := runCLI(t, "ax", "inspect", "nonsense"); code != 2 {
		t.Errorf("unknown section: exit %d", code)
	}
}
