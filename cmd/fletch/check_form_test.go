package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

const formRoutesSrc = `package main

import (
	"github.com/fletchhq/fletch/router"
)

type Feedback struct {
	router.FormErrors
	Token  string ` + "`path:\"token\"`" + `
	Rating int    ` + "`form:\"rating\"`" + `
}

type OpenForm struct {
	router.Public
	router.FormErrors
	Email string ` + "`form:\"email\"`" + `
}

func routes(r *router.Router) {
	router.PostForm(r, "feedback", "/f/{token}", postFeedback)
	router.GetPage(r, "", "/f/{token}", showFeedback)
	router.PutForm(r, "", "/f/{token}", postFeedback)
	router.PatchForm(r, "", "/f/{token}", postFeedback)
	router.DeleteForm(r, "", "/f/{token}", postFeedback)
	router.PostForm(r, "", "/signup", signup)
	router.PostForm(r, "", "/storage/{key...}", signup)
	router.PostForm(r, "", "/rt/o/{token}.gif", signup)
	router.PostForm(r, "", "/f/{token}", postFeedback)
	router.PostForm(r, "feedback", "/other", postFeedback)
	router.DeleteForm(r, "", "/x/u{id}", postFeedback)
}
`

func TestCheckTypedFormRoutes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/routes.go", []byte(formRoutesSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	tree, err := scanTree(".")
	if err != nil {
		t.Fatal(err)
	}

	var methods []string
	for _, r := range findRoutes(tree) {
		methods = append(methods, r.method+" "+r.pattern)
	}
	for _, want := range []string{"POST /f/{token}", "GET /f/{token}", "PUT /f/{token}", "PATCH /f/{token}", "DELETE /f/{token}", "POST /storage/{key...}"} {
		if !slices.Contains(methods, want) {
			t.Errorf("findRoutes missed %s in %v", want, methods)
		}
	}

	got := map[string][]int{}
	for _, d := range checkRoutes(tree) {
		got[d.Code] = append(got[d.Code], d.Line)
	}
	for _, d := range checkAuth(tree) {
		got[d.Code] = append(got[d.Code], d.Line)
		if d.Code == "W0201" && !strings.Contains(d.Message, "Feedback") {
			t.Errorf("W0201 names the wrong input: %s", d.Message)
		}
	}
	want := map[string][]int{
		"W0102": {28},
		"W0101": {29},
		"W0103": {30},
		"W0201": {7},
	}
	for code, lines := range want {
		if !slices.Equal(got[code], lines) {
			t.Errorf("%s at lines %v, want %v (all: %v)", code, got[code], lines, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("unexpected diagnostics: %v", got)
	}
}

const groupRootSrc = `package main

import (
	"github.com/fletchhq/fletch/router"
)

func routes(r *router.Router, dyn string) {
	staff := r.Group("/admin")
	router.GetPage(staff, "admin.index", "", adminIndex)
	router.GetPage(staff, "admin.slash", "/", adminSlash)
	api := r.Group("/api", mw)
	nested := api.Group("/v1")
	router.GetJSON(nested, "v1.index", "", v1Index)
	opaque := r.Group(dyn)
	router.GetPage(opaque, "opaque.index", "", opaqueIndex)
	r.Handle("GET", "", home)
	router.GetPage(r, "root", "", rootIndex)
}
`

func TestCheckGroupRootRoutes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/routes.go", []byte(groupRootSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	tree, err := scanTree(".")
	if err != nil {
		t.Fatal(err)
	}
	var lines []int
	for _, d := range checkRoutes(tree) {
		if d.Code != "W0103" {
			t.Errorf("unexpected %s at line %d: %s", d.Code, d.Line, d.Message)
			continue
		}
		lines = append(lines, d.Line)
	}
	if !slices.Equal(lines, []int{16, 17}) {
		t.Errorf("W0103 at lines %v, want [16 17]", lines)
	}
}

const groupFlowSrc = `package main

import (
	"github.com/fletchhq/fletch/router"
)

type server struct{ admin *router.Router }

func mountAdmin(g *router.Router) {
	router.GetPage(g, "admin.index", "", adminIndex)
}

func adminGroup(r *router.Router) *router.Router { return r.Group("/admin2") }

func routes(r *router.Router, s *server) {
	mountAdmin(r.Group("/admin"))
	g := adminGroup(r)
	router.GetPage(g, "admin2.index", "", adminIndex)
	s.admin = r.Group("/staff")
	router.GetPage(s.admin, "staff.index", "", adminIndex)
}
`

const groupShadowSrc = `package main

import (
	"github.com/fletchhq/fletch/router"
)

func routes(r *router.Router, dyn string) {
	{
		r := r.Group(dyn)
		_ = r
	}
	router.GetPage(r, "root", "", page)
}

func dupes(r *router.Router, dyn string) {
	router.GetPage(r, "dupe", "/a", page)
	d := r.Group(dyn)
	router.GetPage(d, "dupe", "/b", page)
}
`

func checkSrc(t *testing.T, src string) []int {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/routes.go", []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	tree, err := scanTree(".")
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, d := range checkRoutes(tree) {
		out = append(out, d.Line)
		t.Logf("%s line %d", d.Code, d.Line)
	}
	return out
}

func TestCheckGroupFlowAcrossBoundaries(t *testing.T) {
	if got := checkSrc(t, groupFlowSrc); len(got) != 0 {
		t.Errorf("unexpected diagnostics at lines %v", got)
	}
}

func TestCheckShadowedGroupAndDynamicNames(t *testing.T) {
	// line 12: outer root router with "" still reports; line 18: duplicate
	// name under a dynamic group still reports.
	if got := checkSrc(t, groupShadowSrc); !slices.Equal(got, []int{12, 18}) {
		t.Errorf("diagnostic lines %v, want [12 18]", got)
	}
}

const groupStructLitSrc = `package app

import "github.com/fletchhq/fletch/router"

type mounts struct{ staff *router.Router }

func routes(r *router.Router) {
	m := mounts{staff: r.Group("/field")}
	router.GetPage(m.staff, "field.index", "", page)
}
`

const groupMixedSrc = `package app

import "github.com/fletchhq/fletch/router"

func routes(r *router.Router) {
	mount(r.Group("/mixed"))
	mount(r)
}

func mount(g *router.Router) {
	router.GetPage(g, "mixed.index", "", page)
}
`

func TestCheckStructLiteralGroupField(t *testing.T) {
	if got := checkSrc(t, groupStructLitSrc); len(got) != 0 {
		t.Errorf("unexpected diagnostics at lines %v", got)
	}
}

func TestCheckMixedRootAndGroupHelper(t *testing.T) {
	if got := checkSrc(t, groupMixedSrc); !slices.Equal(got, []int{11}) {
		t.Errorf("diagnostic lines %v, want [11]", got)
	}
}
