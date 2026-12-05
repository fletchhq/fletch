package bindgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const tasksGo = `package api

import (
	"context"
	"errors"

	"github.com/fletchhq/fletch/router"
)

type ListTasks struct {
	BoardID int64    ` + "`path:\"id\"`" + `
	Status  string   ` + "`query:\"status\" validate:\"omitempty,oneof=open done\"`" + `
	Limit   uint8    ` + "`query:\"limit\" validate:\"max=50\"`" + `
	Tags    []string ` + "`query:\"tag\" validate:\"max=2\"`" + `
	Ratio   float64  ` + "`query:\"ratio\"`" + `
}

func (in *ListTasks) Authorize(ctx context.Context) error {
	if in.BoardID == 13 {
		return errors.New("no")
	}
	return nil
}

type CreateTask struct {
	router.Public
	BoardID int64  ` + "`path:\"id\" json:\"-\"`" + `
	Title   string ` + "`json:\"title\" validate:\"required,max=10\"`" + `
	Dry     bool   ` + "`query:\"dry\" json:\"-\"`" + `
}

type RenameBoard struct {
	router.Public
	ID   int    ` + "`path:\"id\"`" + `
	Name string ` + "`form:\"name\" validate:\"required,min=2\"`" + `
	Pins []int  ` + "`form:\"pin\"`" + `
}

type HandBound struct{ router.Public }

func (in *HandBound) Bind(c *router.Ctx) error { return nil }

type NotAnInput struct{ X int ` + "`query:\"x\"`" + ` }
`

const sortGo = `package api

import "github.com/fletchhq/fletch/router"

type Sort struct {
	router.Public
	By string ` + "`query:\"by\" validate:\"required,oneof=name date\"`" + `
}
`

const tasksTest = `package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/router"
)

func serve(r *router.Router, method, target, ct, body string) (int, string) {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestGeneratedBinders(t *testing.T) {
	r := router.New()
	router.GetJSON(r, "tasks.list", "/boards/{id}/tasks", func(c *router.Ctx, in *ListTasks) (*ListTasks, error) { return in, nil })
	router.PostJSON(r, "tasks.create", "/boards/{id}/tasks", func(c *router.Ctx, in *CreateTask) (*CreateTask, error) { return in, nil })
	router.PostJSON(r, "boards.rename", "/boards/{id}", func(c *router.Ctx, in *RenameBoard) (*RenameBoard, error) { return in, nil })

	for _, tc := range []struct{ method, target, ct, body string; code int; want string }{
		{"GET", "/boards/7/tasks?status=open&limit=5&tag=a&tag=b&ratio=0.5", "", "", 200, ` + "`" + `{"BoardID":7,"Status":"open","Limit":5,"Tags":["a","b"],"Ratio":0.5}` + "`" + `},
		{"GET", "/boards/7/tasks", "", "", 200, ` + "`" + `{"BoardID":7,"Status":"","Limit":0,"Tags":null,"Ratio":0}` + "`" + `},
		{"GET", "/boards/x/tasks", "", "", 400, ` + "`" + `{"error":"must be an integer","field":"id"}` + "`" + `},
		{"GET", "/boards/7/tasks?status=closed", "", "", 400, ` + "`" + `{"error":"must be one of open, done","field":"status"}` + "`" + `},
		{"GET", "/boards/7/tasks?limit=300", "", "", 400, ` + "`" + `{"error":"must be a non-negative integer","field":"limit"}` + "`" + `},
		{"GET", "/boards/7/tasks?limit=51", "", "", 400, ` + "`" + `{"error":"must be at most 50","field":"limit"}` + "`" + `},
		{"GET", "/boards/7/tasks?tag=a&tag=b&tag=c", "", "", 400, ` + "`" + `{"error":"must be at most 2 values","field":"tag"}` + "`" + `},
		{"GET", "/boards/13/tasks", "", "", 403, ` + "`" + `{"error":"forbidden"}` + "`" + `},
		{"POST", "/boards/3/tasks?dry=true", "application/json", ` + "`" + `{"title":"write"}` + "`" + `, 200, ` + "`" + `{"title":"write"}` + "`" + `},
		{"POST", "/boards/3/tasks", "application/json", ` + "`" + `{"title":""}` + "`" + `, 400, ` + "`" + `{"error":"is required","field":"title"}` + "`" + `},
		{"POST", "/boards/3/tasks", "application/json", ` + "`" + `{"title":"x"}{}` + "`" + `, 400, ` + "`" + `{"error":"invalid JSON body: unexpected trailing data"}` + "`" + `},
		{"POST", "/boards/4", "application/x-www-form-urlencoded", "name=Launch&pin=1&pin=2", 200, ` + "`" + `{"ID":4,"Name":"Launch","Pins":[1,2]}` + "`" + `},
		{"POST", "/boards/4", "application/x-www-form-urlencoded", "name=L", 400, ` + "`" + `{"error":"must be at least 2 characters","field":"name"}` + "`" + `},
		{"POST", "/boards/4", "application/x-www-form-urlencoded", "name=ok&pin=z", 400, ` + "`" + `{"error":"must be an integer","field":"pin"}` + "`" + `},
	} {
		code, body := serve(r, tc.method, tc.target, tc.ct, tc.body)
		if code != tc.code || body != tc.want {
			t.Errorf("%s %s: %d %s, want %d %s", tc.method, tc.target, code, body, tc.code, tc.want)
		}
	}
	if code, _ := serve(r, "POST", "/boards/3/tasks?dry=true", "application/json", ` + "`" + `{"title":"write"}` + "`" + `); code != http.StatusOK {
		t.Fatal(code)
	}
}
`

func TestGenerate(t *testing.T) {
	routerDir, _ := filepath.Abs("..")
	mod := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":            "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch/router v0.0.0\n\nreplace github.com/fletchhq/fletch/router => " + routerDir + "\n",
		"api/tasks.go":      tasksGo,
		"api/sort.go":       sortGo,
		"api/tasks_test.go": tasksTest,
		"api/stale_bind.go": header + "\n\npackage api\n",
	} {
		p := filepath.Join(mod, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(mod, "api")
	wrote, err := Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(wrote) != 2 || filepath.Base(wrote[0]) != "sort_bind.go" || filepath.Base(wrote[1]) != "tasks_bind.go" {
		t.Fatalf("wrote %v", wrote)
	}
	if _, err := os.Stat(filepath.Join(dir, "stale_bind.go")); !os.IsNotExist(err) {
		t.Fatal("stale generated file was kept")
	}
	src, _ := os.ReadFile(wrote[1])
	code := string(src)
	for _, want := range []string{"func (in *ListTasks) Bind(", "func (in *CreateTask) Bind(", "func (in *RenameBoard) Bind("} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, bad := range []string{"reflect", "HandBound", "NotAnInput", "BindStruct"} {
		if strings.Contains(code, bad) {
			t.Errorf("generated code mentions %s:\n%s", bad, code)
		}
	}
	cmd := exec.Command("go", "test", "-count=1", "./...")
	cmd.Dir = mod
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, code)
	}
}

func TestGenerateRejectsUnsupportedTypes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n\ntype X struct {\n\tPublic\n\tM map[string]int `query:\"m\"`\n}\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if _, err := Files(dir); err == nil || !strings.Contains(err.Error(), "unsupported query type map[string]int") {
		t.Fatalf("err = %v", err)
	}
}

const formGo = `package forms

import "github.com/fletchhq/fletch/router"

type Settings struct {
	router.Public
	Notify  bool     ` + "`form:\"notify\"`" + `
	Email   string   ` + "`form:\"email,trim\" validate:\"required\"`" + `
	Age     int      ` + "`form:\"age\"`" + `
	TagIDs  []int64  ` + "`form:\"tag_ids\"`" + `
	Labels  []string ` + "`form:\"label,trim\"`" + `
	Page    uint     ` + "`query:\"page\"`" + `
	Verbose bool     ` + "`query:\"verbose\"`" + `
	Q       string   ` + "`query:\"q,trim\"`" + `
}

type SettingsRef Settings

func (in *SettingsRef) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }
`

const formTest = `package forms

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/router"
)

func TestGeneratedMatchesBindStruct(t *testing.T) {
	r := router.New()
	router.PostJSON(r, "", "/gen", func(c *router.Ctx, in *Settings) (*Settings, error) { return in, nil })
	router.PostJSON(r, "", "/ref", func(c *router.Ctx, in *SettingsRef) (*SettingsRef, error) { return in, nil })
	for _, q := range []string{
		"email=a@b.c",
		"email=+a@b.c+&notify=on",
		"email=a@b.c&notify=false&notify=true",
		"email=a@b.c&notify=0",
		"email=a@b.c&notify=YES&age=&tag_ids=&tag_ids=4&label=+x+&label=",
		"email=+&notify=maybe",
		"email=a@b.c&age=x",
	} {
		var bodies [2]string
		for i, path := range []string{"/gen", "/ref"} {
			req := httptest.NewRequest("POST", path+"?page=&verbose=on&q=+hi+", strings.NewReader(q))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			bodies[i] = rec.Body.String()
		}
		if bodies[0] != bodies[1] {
			t.Errorf("%s:\ngenerated  %s\nBindStruct %s", q, bodies[0], bodies[1])
		}
	}
	var s Settings
	req := httptest.NewRequest("POST", "/gen?verbose=on&q=+hi+", strings.NewReader("email=+a@b.c+&notify=false&notify=on&tag_ids=&tag_ids=4"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	json.Unmarshal(rec.Body.Bytes(), &s)
	if !s.Notify || !s.Verbose || s.Email != "a@b.c" || s.Q != "hi" || len(s.TagIDs) != 1 || s.TagIDs[0] != 4 {
		t.Fatalf("generated bind: %s", rec.Body.String())
	}
}
`

func TestGeneratedFormBindingMatchesBindStruct(t *testing.T) {
	routerDir, _ := filepath.Abs("..")
	mod := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":              "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch/router v0.0.0\n\nreplace github.com/fletchhq/fletch/router => " + routerDir + "\n",
		"forms/forms.go":      formGo,
		"forms/forms_test.go": formTest,
	} {
		p := filepath.Join(mod, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wrote, err := Generate(filepath.Join(mod, "forms"))
	if err != nil {
		t.Fatal(err)
	}
	src, _ := os.ReadFile(wrote[0])
	cmd := exec.Command("go", "test", "-count=1", "./...")
	cmd.Dir = mod
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, src)
	}
}

func TestGenerateRejectsBadTagOptions(t *testing.T) {
	for src, want := range map[string]string{
		"package a\n\ntype X struct {\n\tPublic\n\tN int `form:\"n,trim\"`\n}\n":      "trim needs a string field",
		"package a\n\ntype X struct {\n\tPublic\n\tS string `query:\"s,lower\"`\n}\n": `unknown query tag option "lower"`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o644); err != nil {
			t.Fatalf("os.WriteFile: %v", err)
		}
		if _, err := Files(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}
