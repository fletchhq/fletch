package bindgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const helpersGo = `package differentname

import "context"

type Auth struct{}

func (Auth) Authorize(ctx context.Context) error { return nil }

type Fields struct {
	Name string ` + "`form:\"name\" validate:\"required\"`" + `
}
`

const itemsGo = `package items

import (
	"mime/multipart"

	"qa.invalid/app/helpers"
	"github.com/fletchhq/fletch/router"
)

type Named struct {
	differentname.Auth
	differentname.Fields
}

type NamedRef Named

func (in *NamedRef) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }

type Shared struct {
	Q string ` + "`query:\"q\"`" + `
}

type Left struct{ *Shared }

type Shadowed struct {
	router.Public
	Left
	Shared string
}

type ShadowedRef Shadowed

func (in *ShadowedRef) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }

type WrongLimit struct {
	router.Public
	Name string ` + "`form:\"name\"`" + `
}

func (WrongLimit) MaxFormBytes() int { return 1 << 30 }

type ZeroLimit struct {
	router.Public
	Name string ` + "`form:\"name\"`" + `
}

func (ZeroLimit) MaxFormBytes() int64 { return 0 }

type ZeroLimitRef ZeroLimit

func (ZeroLimitRef) MaxFormBytes() int64 { return 0 }

func (in *ZeroLimitRef) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }

type Collect struct {
	router.FormErrors
	router.Public
	Photo *multipart.FileHeader ` + "`form:\"photo\" validate:\"required\"`" + `
	Other string                ` + "`form:\"other\" validate:\"required\"`" + `
	N     int                   ` + "`form:\"n\" validate:\"min=5\"`" + `
	Tags  []int                 ` + "`form:\"tag\" validate:\"min=1\"`" + `
	Age   int                   ` + "`query:\"age\" validate:\"omitempty,min=13\"`" + `
}

type CollectRef Collect

func (in *CollectRef) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }
`

const itemsTest = `package items

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/router"
)

var collected = map[string]string{}

func errorsOf(errs []*router.BindError) string {
	var parts []string
	for _, e := range errs {
		parts = append(parts, e.Field+": "+e.Msg)
	}
	return strings.Join(parts, "; ")
}

func newRouter() *router.Router {
	r := router.New()
	router.PostJSON(r, "", "/gen/named", func(c *router.Ctx, in *Named) (*Named, error) { return in, nil })
	router.PostJSON(r, "", "/ref/named", func(c *router.Ctx, in *NamedRef) (*Named, error) { return (*Named)(in), nil })
	router.GetJSON(r, "", "/gen/shadow", func(c *router.Ctx, in *Shadowed) (string, error) { return in.Left.Shared.Q + "|" + in.Shared, nil })
	router.GetJSON(r, "", "/ref/shadow", func(c *router.Ctx, in *ShadowedRef) (string, error) { return in.Left.Shared.Q + "|" + in.Shared, nil })
	router.PostJSON(r, "", "/gen/zero", func(c *router.Ctx, in *ZeroLimit) (string, error) { return in.Name, nil })
	router.PostJSON(r, "", "/ref/zero", func(c *router.Ctx, in *ZeroLimitRef) (string, error) { return in.Name, nil })
	router.PostForm(r, "", "/gen/collect", func(c *router.Ctx, in *Collect) (*router.PageResult, error) {
		collected["gen"] = errorsOf(in.Errors()) + fmt.Sprintf(" | N=%d Tags=%v", in.N, in.Tags)
		return router.SeeOther("/"), nil
	})
	router.PostForm(r, "", "/ref/collect", func(c *router.Ctx, in *CollectRef) (*router.PageResult, error) {
		collected["ref"] = errorsOf(in.Errors()) + fmt.Sprintf(" | N=%d Tags=%v", in.N, in.Tags)
		return router.SeeOther("/"), nil
	})
	return r
}

func do(r *router.Router, method, target, ct string, body []byte) (int, string) {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func both(t *testing.T, r *router.Router, method, path, ct string, body []byte) (int, string) {
	t.Helper()
	gc, gb := do(r, method, "/gen"+path, ct, body)
	rc, rb := do(r, method, "/ref"+path, ct, body)
	if gc != rc || gb != rb {
		t.Errorf("%s %s:\ngenerated  %d %s\nBindStruct %d %s", method, path, gc, gb, rc, rb)
	}
	return gc, gb
}

const form = "application/x-www-form-urlencoded"

func TestPackageNameDiffersFromPath(t *testing.T) {
	r := newRouter()
	if code, body := both(t, r, "POST", "/named", form, []byte("name=Ann")); code != 200 || body != ` + "`" + `{"Name":"Ann"}` + "`" + ` {
		t.Errorf("%d %s", code, body)
	}
	if code, body := both(t, r, "POST", "/named", form, nil); code != 400 || !strings.Contains(body, ` + "`" + `"field":"name"` + "`" + `) {
		t.Errorf("%d %s", code, body)
	}
}

func TestShadowedEmbeddedPointer(t *testing.T) {
	r := newRouter()
	if code, body := both(t, r, "GET", "/shadow?q=hi", "", nil); code != 200 || body != ` + "`" + `"hi|"` + "`" + ` {
		t.Errorf("%d %s", code, body)
	}
}

func TestZeroFormLimitIsDefault(t *testing.T) {
	r := newRouter()
	if code, body := both(t, r, "POST", "/zero", form, []byte("name=Ann")); code != 200 || body != ` + "`" + `"Ann"` + "`" + ` {
		t.Errorf("small form: %d %s", code, body)
	}
	big := []byte("name=" + strings.Repeat("x", 2<<20))
	if code, body := both(t, r, "POST", "/zero", form, big); code != 400 || !strings.Contains(body, "too large") {
		t.Errorf("2 MiB form: %d %s", code, body)
	}
}

func TestFormErrorsCollectAll(t *testing.T) {
	r := newRouter()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	mw.WriteField("n", "x")
	mw.WriteField("tag", "1")
	mw.WriteField("tag", "y")
	mw.Close()
	multi := []struct {
		target, ct string
		body       []byte
		want       string
	}{
		{"/collect?age=3", mw.FormDataContentType(), b.Bytes(),
			"n: must be an integer; tag: must be an integer; photo: is required; other: is required; age: must be at least 13 | N=0 Tags=[]"},
		{"/collect", form, []byte(url.Values{"n": {"2"}, "tag": {""}}.Encode()),
			"photo: is required; other: is required; n: must be at least 5; tag: must be at least 1 values | N=2 Tags=[]"},
	}
	for _, tc := range multi {
		for _, p := range []string{"/gen", "/ref"} {
			do(r, "POST", p+tc.target, tc.ct, tc.body)
		}
		if collected["gen"] != collected["ref"] || collected["gen"] != tc.want {
			t.Errorf("%s:\ngenerated  %s\nBindStruct %s\nwant       %s", tc.target, collected["gen"], collected["ref"], tc.want)
		}
	}
}
`

func TestGenerateRegressions(t *testing.T) {
	routerDir, _ := filepath.Abs("..")
	mod := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":              "module qa.invalid/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch/router v0.0.0\n\nreplace github.com/fletchhq/fletch/router => " + routerDir + "\n",
		"helpers/helpers.go":  helpersGo,
		"items/items.go":      itemsGo,
		"items/items_test.go": itemsTest,
	} {
		p := filepath.Join(mod, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Generate(filepath.Join(mod, "items")); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(mod, "items", "items_bind.go"))
	if err != nil {
		t.Fatal(err)
	}
	code := string(src)
	for _, want := range []string{
		"func (in *Named) Bind(",
		`c.FormValue("name")`,
		"if in.Left.Shared == nil {\n\t\tin.Left.Shared = new(Shared)\n\t}",
		"func (in *WrongLimit) Bind(",
		"func (in *ZeroLimit) Bind(",
		"func (in *Collect) Bind(",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q in:\n%s", want, code)
		}
	}
	wrong := code[strings.Index(code, "func (in *WrongLimit) Bind("):strings.Index(code, "func (in *ZeroLimit) Bind(")]
	if strings.Contains(wrong, "MaxFormBytes") || !strings.Contains(wrong, "c.ParseForm()") {
		t.Errorf("MaxFormBytes() int must not be used as a FormLimiter:\n%s", wrong)
	}
	cmd := exec.Command("go", "test", "-count=1", "./...")
	cmd.Dir = mod
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, code)
	}
}

const unitsGo = `package units

type Bytes = int64

type Size = Bytes

type Distinct int64
`

const limitsGo = `package limits

import (
	"github.com/fletchhq/fletch/router"
	"qa.invalid/app/units"
)

type Bytes = int64

type MyInt int

type LocalAlias struct {
	router.Public
	Name string ` + "`form:\"name\"`" + `
}

func (LocalAlias) MaxFormBytes() Bytes { return 8 }

type ImportedAlias struct {
	router.Public
	Name string ` + "`form:\"name\"`" + `
}

func (ImportedAlias) MaxFormBytes() units.Size { return 8 }

type DistinctLocal struct {
	router.Public
	Name string ` + "`form:\"name\"`" + `
}

func (DistinctLocal) MaxFormBytes() MyInt { return 8 }

type DistinctImported struct {
	router.Public
	Name string ` + "`form:\"name\"`" + `
}

func (DistinctImported) MaxFormBytes() units.Distinct { return 8 }

var (
	_ router.FormLimiter = LocalAlias{}
	_ router.FormLimiter = ImportedAlias{}
)
`

func TestFormLimitThroughAliases(t *testing.T) {
	routerDir, _ := filepath.Abs("..")
	mod := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":           "module qa.invalid/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch/router v0.0.0\n\nreplace github.com/fletchhq/fletch/router => " + routerDir + "\n",
		"units/units.go":   unitsGo,
		"limits/limits.go": limitsGo,
	} {
		p := filepath.Join(mod, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Generate(filepath.Join(mod, "limits")); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(mod, "limits", "limits_bind.go"))
	if err != nil {
		t.Fatal(err)
	}
	code := string(src)
	body := func(name string) string {
		i := strings.Index(code, "func (in *"+name+") Bind(")
		if i < 0 {
			t.Fatalf("no binder for %s:\n%s", name, code)
		}
		rest := code[i:]
		if j := strings.Index(rest[1:], "\nfunc "); j >= 0 {
			rest = rest[:j+1]
		}
		return rest
	}
	for _, name := range []string{"LocalAlias", "ImportedAlias"} {
		if !strings.Contains(body(name), "c.ParseFormLimit(in.MaxFormBytes())") {
			t.Errorf("%s: MaxFormBytes returning an alias of int64 must set the form limit:\n%s", name, body(name))
		}
	}
	for _, name := range []string{"DistinctLocal", "DistinctImported"} {
		if b := body(name); strings.Contains(b, "MaxFormBytes") || !strings.Contains(b, "c.ParseForm()") {
			t.Errorf("%s: a distinct type is not a FormLimiter:\n%s", name, b)
		}
	}
	cmd := exec.Command("go", "vet", "./...")
	cmd.Dir = mod
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, code)
	}
}
