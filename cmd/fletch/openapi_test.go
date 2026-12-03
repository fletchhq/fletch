package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const openapiAPISrc = `package api

import (
	"net/http"
	"time"

	"github.com/fletchhq/fletch/router"
)

type User struct {
	ID    int64  ` + "`json:\"id\"`" + `
	Email string ` + "`json:\"email\"`" + `
	token string
}

type Audit struct {
	CreatedAt time.Time ` + "`json:\"created_at\"`" + `
}

type Board struct {
	Audit
	ID    int64    ` + "`json:\"id\"`" + `
	Name  string   ` + "`json:\"name\"`" + `
	Owner *User    ` + "`json:\"owner,omitempty\"`" + `
	Tags  []string ` + "`json:\"tags\"`" + `
	Skip  string   ` + "`json:\"-\"`" + `
}

type GetBoard struct {
	router.Public
	ID      int64 ` + "`path:\"id\"`" + `
	Verbose bool  ` + "`query:\"verbose\"`" + `
}

type CreateBoard struct {
	router.Public
	Name string ` + "`json:\"name\" validate:\"required,min=1,max=80\"`" + `
	Kind string ` + "`json:\"kind\" validate:\"oneof=public private\"`" + `
}

type ListBoards struct{ router.Public }

type Login struct {
	router.Public
	router.FormErrors
	Email string ` + "`form:\"email\" validate:\"required\"`" + `
}

func routes(r *router.Router) {
	router.GetJSON(r, "board.get", "/boards/{id}", getBoard)
	router.PostJSON(r, "board.create", "/boards", func(c *router.Ctx, in *CreateBoard) (Board, error) { return Board{}, nil })
	v1 := r.Group("/v1")
	router.GetJSON[ListBoards, []Board](v1, "board.list", "/boards", listBoards)
	r.Handle(http.MethodGet, "/healthz", http.HandlerFunc(health))
	router.PostForm(r, "login", "/login", login)
	router.GetText(r, "robots", "/robots.txt", robots)
	r.Handle(http.MethodGet, "/files/{path...}", http.HandlerFunc(health))
}

func getBoard(c *router.Ctx, in *GetBoard) (Board, error) { return Board{}, nil }
func listBoards(c *router.Ctx, in *ListBoards) ([]Board, error) { return nil, nil }
func login(c *router.Ctx, in *Login) (*router.PageResult, error) { return nil, nil }
func robots(c *router.Ctx, in *ListBoards) (string, error) { return "", nil }
func health(w http.ResponseWriter, r *http.Request) {}
`

func openapiProject(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{"go.mod": "module example.com/boards\n\ngo 1.27\n", "api/routes.go": openapiAPISrc})
}

func jget(t *testing.T, v any, path ...string) any {
	t.Helper()
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("at %q: %v is not an object", p, v)
		}
		next, ok := m[p]
		if !ok {
			t.Fatalf("no %q", p)
		}
		v = next
	}
	return v
}

func TestGenOpenAPIDescribesRoutesAndTypes(t *testing.T) {
	openapiProject(t)
	out, errOut, code := runCLI(t, "gen", "openapi", "--out", "-")
	if code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["openapi"] != "3.1.0" || jget(t, doc, "info", "title") != "boards" {
		t.Fatalf("header: %v %v", doc["openapi"], doc["info"])
	}
	paths := jget(t, doc, "paths").(map[string]any)
	for _, want := range []string{"/boards/{id}", "/boards", "/v1/boards", "/healthz", "/login", "/robots.txt", "/files/{path}"} {
		if _, ok := paths[want]; !ok {
			t.Errorf("no path %s in %v", want, keysOf(paths))
		}
	}

	get := jget(t, paths, "/boards/{id}", "get").(map[string]any)
	if get["operationId"] != "board.get" {
		t.Errorf("operationId = %v", get["operationId"])
	}
	params := get["parameters"].([]any)
	byName := map[string]map[string]any{}
	for _, p := range params {
		pm := p.(map[string]any)
		byName[pm["name"].(string)] = pm
	}
	if byName["id"]["in"] != "path" || byName["id"]["required"] != true || jget(t, byName["id"], "schema", "type") != "integer" {
		t.Errorf("id param = %v", byName["id"])
	}
	if byName["verbose"]["in"] != "query" || jget(t, byName["verbose"], "schema", "type") != "boolean" {
		t.Errorf("verbose param = %v", byName["verbose"])
	}
	if ref := jget(t, get, "responses", "200", "content", "application/json", "schema", "$ref"); ref != "#/components/schemas/Board" {
		t.Errorf("200 schema = %v", ref)
	}
	if ref := jget(t, get, "responses", "default", "content", "application/problem+json", "schema", "$ref"); ref != "#/components/schemas/Problem" {
		t.Errorf("default response = %v", ref)
	}

	post := jget(t, paths, "/boards", "post").(map[string]any)
	body := jget(t, post, "requestBody", "content", "application/json", "schema").(map[string]any)
	name := jget(t, body, "properties", "name").(map[string]any)
	if name["minLength"] != float64(1) || name["maxLength"] != float64(80) || strings.Join(strs(body["required"]), ",") != "name" {
		t.Errorf("create body = %v", body)
	}
	if enum := jget(t, body, "properties", "kind", "enum").([]any); len(enum) != 2 || enum[0] != "public" {
		t.Errorf("kind enum = %v", enum)
	}

	list := jget(t, paths, "/v1/boards", "get", "responses", "200", "content", "application/json", "schema").(map[string]any)
	if list["type"] != "array" || jget(t, list, "items", "$ref") != "#/components/schemas/Board" {
		t.Errorf("list schema = %v", list)
	}
	if jget(t, paths, "/healthz", "get", "responses", "200", "description") != "OK" {
		t.Error("handler route lost")
	}
	if _, ok := jget(t, paths, "/login", "post", "requestBody", "content").(map[string]any)["application/x-www-form-urlencoded"]; !ok {
		t.Error("form route has no form body")
	}
	if jget(t, paths, "/robots.txt", "get", "responses", "200", "content", "text/plain", "schema", "type") != "string" {
		t.Error("text route")
	}

	schemas := jget(t, doc, "components", "schemas").(map[string]any)
	board := schemas["Board"].(map[string]any)
	props := board["properties"].(map[string]any)
	for _, want := range []string{"id", "name", "owner", "tags", "created_at"} {
		if _, ok := props[want]; !ok {
			t.Errorf("Board lacks %s (embedded fields are flattened): %v", want, keysOf(props))
		}
	}
	if _, ok := props["Skip"]; ok {
		t.Error("json:\"-\" field was described")
	}
	if got := strings.Join(strs(board["required"]), ","); got != "created_at,id,name,tags" {
		t.Errorf("Board required = %s (owner is omitempty)", got)
	}
	if jget(t, props, "created_at", "format") != "date-time" {
		t.Error("time.Time is not date-time")
	}
	user := schemas["User"].(map[string]any)["properties"].(map[string]any)
	if _, leaked := user["token"]; leaked {
		t.Error("unexported field described")
	}
	if schemas["Problem"] == nil {
		t.Error("no Problem schema")
	}

	again, _, _ := runCLI(t, "gen", "openapi", "--out", "-")
	if again != out {
		t.Error("two runs differ")
	}
}

func keysOf(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func strs(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestGenOpenAPIWritesFileAndCheckNoticesStaleness(t *testing.T) {
	openapiProject(t)
	if out, _, code := runCLI(t, "gen", "openapi"); code != 0 || !strings.Contains(out, "wrote openapi.json") {
		t.Fatalf("gen openapi: exit %d %q", code, out)
	}
	if out, _, _ := runCLI(t, "gen", "openapi"); !strings.Contains(out, "up to date") {
		t.Fatalf("second run: %q", out)
	}
	diags := func() string {
		out, errOut, code := runCLI(t, "check", "--json", "--go=false")
		if code != 0 {
			t.Fatalf("check: exit %d %s %s", code, out, errOut)
		}
		return out
	}
	if out := diags(); strings.Contains(out, codeOpenAPIStale) {
		t.Fatalf("fresh openapi.json flagged:\n%s", out)
	}
	src, _ := os.ReadFile("api/routes.go")
	writeFiles(t, map[string]string{"api/routes.go": strings.Replace(string(src), `router.GetText(r, "robots"`, `router.GetText(r, "robots2", "/humans.txt", robots)`+"\n\t"+`router.GetText(r, "robots"`, 1)})
	if out := diags(); !strings.Contains(out, codeOpenAPIStale) || !strings.Contains(out, "run fletch gen openapi") {
		t.Fatalf("stale openapi.json not flagged:\n%s", out)
	}
	runCLI(t, "gen", "openapi")
	if out := diags(); strings.Contains(out, codeOpenAPIStale) {
		t.Fatalf("regenerated openapi.json still flagged:\n%s", out)
	}
	if _, errOut, code := runCLI(t, "gen", "openapi", "extra"); code != 2 {
		t.Fatalf("extra arg: exit %d %s", code, errOut)
	}
}

func TestGenOpenAPIOperationIDsAreUnique(t *testing.T) {
	for _, tc := range []struct {
		name, opt string
		want      map[string]string
	}{
		{"unnamed", "", map[string]string{"/": "getRoot", "/root": "getRoot2", "/root/": "getRoot3"}},
		{"named", `, router.WithName("listings.root")`, map[string]string{"/": "getRoot", "/root": "listings.root", "/root/": "getRoot2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			src := `package api

import (
	"net/http"

	"github.com/fletchhq/fletch/router"
)

func routes(r *router.Router) {
	r.Handle(http.MethodGet, "/", http.HandlerFunc(search))
	r.Handle(http.MethodGet, "/root", http.HandlerFunc(search)` + tc.opt + `)
	r.Handle(http.MethodGet, "/root/", http.HandlerFunc(search))
}

func search(w http.ResponseWriter, r *http.Request) {}
`
			writeFiles(t, map[string]string{"go.mod": "module example.com/listings\n\ngo 1.27\n", "api/routes.go": src})
			out, errOut, code := runCLI(t, "gen", "openapi", "--out", "-")
			if code != 0 {
				t.Fatalf("exit %d %s", code, errOut)
			}
			var doc map[string]any
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatal(err)
			}
			seen := map[string]string{}
			for p, want := range tc.want {
				got := jget(t, doc, "paths", p, "get", "operationId").(string)
				if got != want {
					t.Errorf("GET %s operationId = %q, want %q", p, got, want)
				}
				if other, dup := seen[got]; dup {
					t.Errorf("GET %s and GET %s share operationId %q", p, other, got)
				}
				seen[got] = p
			}
		})
	}
}
