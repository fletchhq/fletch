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
