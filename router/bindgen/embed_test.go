package bindgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const webGo = `package web

import (
	"context"
	"errors"
)

type userKey struct{}

func WithUser(ctx context.Context) context.Context { return context.WithValue(ctx, userKey{}, 1) }

type SignedIn struct{}

func (SignedIn) Authorize(ctx context.Context) error {
	if ctx.Value(userKey{}) == nil {
		return errors.New("sign in")
	}
	return nil
}

type ContactFields struct {
	First string ` + "`form:\"first,trim\" validate:\"required\"`" + `
	Email string ` + "`form:\"email\" validate:\"required\"`" + `
	Phone string ` + "`form:\"phone\" validate:\"required\"`" + `
	Tags  []int  ` + "`form:\"tag\"`" + `
	noted
}

type noted struct {
	Note string ` + "`form:\"note\" validate:\"max=5\"`" + `
}

type Paging struct {
	Page int ` + "`query:\"page\" validate:\"max=9\"`" + `
}
`

const contactsGo = `package contacts

import (
	"context"
	mp "mime/multipart"

	"example.com/app/web"
	"github.com/fletchhq/fletch/router"
)

type signedIn struct{}

func (signedIn) Authorize(ctx context.Context) error { return web.SignedIn{}.Authorize(ctx) }

type Walkthrough struct {
	signedIn
	On bool ` + "`query:\"walkthrough\"`" + `
}

type wrapper struct{ web.SignedIn }

type Nested struct {
	wrapper
	Q string ` + "`query:\"q\"`" + `
}

type EditContact struct {
	web.SignedIn
	web.ContactFields
	ID    int64  ` + "`path:\"id\"`" + `
	Email string ` + "`form:\"email_override\"`" + `
	Alt   string ` + "`form:\"first\"`" + `
}

type EditContactRef EditContact

func (in *EditContactRef) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }

type Paged struct {
	router.Public
	*web.Paging
	Q string ` + "`query:\"q\"`" + `
}

type PagedRef Paged

func (in *PagedRef) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }

type Upload struct {
	web.SignedIn
	Caption string        ` + "`form:\"caption\"`" + `
	Photo   *mp.FileHeader   ` + "`form:\"photo\" validate:\"required\"`" + `
	Extras  []*mp.FileHeader ` + "`form:\"extra\" validate:\"max=2\"`" + `
}

type BigUpload struct{ Upload }

func (BigUpload) MaxFormBytes() int64 { return 4 << 20 }

type UploadRef Upload

func (in *UploadRef) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }

type BigUploadRef BigUpload

func (BigUploadRef) MaxFormBytes() int64 { return 4 << 20 }

func (in *BigUploadRef) Bind(c *router.Ctx) error { return router.BindStruct(c, in) }
`

const contactsTest = `package contacts

import (
	"bytes"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/app/web"
	"github.com/fletchhq/fletch/router"
)

type fileSummary struct {
	Caption string
	Photo   string
	Size    int64
	Extras  int
}

func summary(caption string, photo *multipart.FileHeader, extras []*multipart.FileHeader) fileSummary {
	s := fileSummary{Caption: caption, Extras: len(extras)}
	if photo != nil {
		s.Photo, s.Size = photo.Filename, photo.Size
	}
	return s
}

func newRouter() *router.Router {
	r := router.New()
	router.GetJSON(r, "", "/walk", func(c *router.Ctx, in *Walkthrough) (*Walkthrough, error) { return in, nil })
	router.GetJSON(r, "", "/nested", func(c *router.Ctx, in *Nested) (*Nested, error) { return in, nil })
	router.PostJSON(r, "", "/gen/contacts/{id}", func(c *router.Ctx, in *EditContact) (*EditContact, error) { return in, nil })
	router.PostJSON(r, "", "/ref/contacts/{id}", func(c *router.Ctx, in *EditContactRef) (*EditContact, error) { return (*EditContact)(in), nil })
	router.GetJSON(r, "", "/gen/paged", func(c *router.Ctx, in *Paged) (*Paged, error) { return in, nil })
	router.GetJSON(r, "", "/ref/paged", func(c *router.Ctx, in *PagedRef) (*Paged, error) { return (*Paged)(in), nil })
	router.PostJSON(r, "", "/gen/upload", func(c *router.Ctx, in *Upload) (fileSummary, error) { return summary(in.Caption, in.Photo, in.Extras), nil })
	router.PostJSON(r, "", "/ref/upload", func(c *router.Ctx, in *UploadRef) (fileSummary, error) { return summary(in.Caption, in.Photo, in.Extras), nil })
	router.PostJSON(r, "", "/gen/big", func(c *router.Ctx, in *BigUpload) (fileSummary, error) { return summary(in.Caption, in.Photo, in.Extras), nil })
	router.PostJSON(r, "", "/ref/big", func(c *router.Ctx, in *BigUploadRef) (fileSummary, error) { return summary(in.Caption, in.Photo, in.Extras), nil })
	return r
}

func do(r *router.Router, method, target, ct string, body []byte, signed bool) (int, string) {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if signed {
		req = req.WithContext(web.WithUser(req.Context()))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func multipartBody(t *testing.T, fields map[string]string, files map[string][]int) (string, []byte) {
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	for name, sizes := range files {
		for i, n := range sizes {
			fw, err := mw.CreateFormFile(name, name+string(rune('a'+i))+".jpg")
			if err != nil {
				t.Fatal(err)
			}
			fw.Write(bytes.Repeat([]byte{'x'}, n))
		}
	}
	mw.Close()
	return mw.FormDataContentType(), b.Bytes()
}

func TestEmbeddedMixins(t *testing.T) {
	r := newRouter()
	for _, tc := range []struct {
		target string
		signed bool
		code   int
		want   string
	}{
		{"/walk?walkthrough=1", true, 200, ` + "`" + `{"On":true}` + "`" + `},
		{"/walk?walkthrough=1", false, 403, ` + "`" + `{"error":"forbidden"}` + "`" + `},
		{"/walk?walkthrough=x", true, 400, ` + "`" + `{"error":"must be true or false","field":"walkthrough"}` + "`" + `},
		{"/nested?q=hi", true, 200, ` + "`" + `{"Q":"hi"}` + "`" + `},
		{"/nested?q=hi", false, 403, ` + "`" + `{"error":"forbidden"}` + "`" + `},
	} {
		if code, body := do(r, "GET", tc.target, "", nil, tc.signed); code != tc.code || body != tc.want {
			t.Errorf("%s signed=%v: %d %s, want %d %s", tc.target, tc.signed, code, body, tc.code, tc.want)
		}
	}
}

func TestEmbeddedGeneratedMatchesBindStruct(t *testing.T) {
	r := newRouter()
	form := "application/x-www-form-urlencoded"
	type req struct {
		method, path, ct string
		body             []byte
		signed           bool
	}
	cases := []req{
		{"POST", "/contacts/4", form, []byte("first=+Ann+&email=a@b.c&phone=555&email_override=o@b.c&tag=1&tag=2&note=hi"), true},
		{"POST", "/contacts/4", form, []byte("first=Ann&email=a@b.c"), true},
		{"POST", "/contacts/4", form, []byte("phone=1&note=too+long"), true},
		{"POST", "/contacts/4", form, []byte("phone=1&tag=x"), true},
		{"POST", "/contacts/4", form, []byte("phone=1"), false},
		{"GET", "/paged?page=3&q=x", "", nil, false},
		{"GET", "/paged?page=10", "", nil, false},
		{"GET", "/paged", "", nil, false},
		{"POST", "/upload", form, []byte("caption=x"), true},
	}
	add := func(path string, fields map[string]string, files map[string][]int) {
		ct, body := multipartBody(t, fields, files)
		cases = append(cases, req{"POST", path, ct, body, true})
	}
	add("/upload", map[string]string{"caption": "home"}, map[string][]int{"photo": {10}, "extra": {1, 2}})
	add("/upload", map[string]string{"caption": "home"}, map[string][]int{"extra": {1}})
	add("/upload", nil, map[string][]int{"photo": {1}, "extra": {1, 1, 1}})
	add("/upload", nil, map[string][]int{"photo": {2 << 20}})
	add("/big", nil, map[string][]int{"photo": {2 << 20}})
	add("/big", nil, map[string][]int{"photo": {5 << 20}})

	var bodies []string
	for _, tc := range cases {
		var got [2]string
		var codes [2]int
		for i, prefix := range []string{"/gen", "/ref"} {
			codes[i], got[i] = do(r, tc.method, prefix+tc.path, tc.ct, tc.body, tc.signed)
		}
		if codes[0] != codes[1] || got[0] != got[1] {
			t.Errorf("%s %s %.60q:\ngenerated  %d %s\nBindStruct %d %s", tc.method, tc.path, tc.body, codes[0], got[0], codes[1], got[1])
		}
		bodies = append(bodies, got[0])
	}
	for i, want := range []string{
		` + "`" + `{"First":"","Phone":"555","Tags":[1,2],"Note":"hi","ID":4,"Email":"o@b.c","Alt":" Ann "}` + "`" + `,
		` + "`" + `{"error":"is required","field":"phone"}` + "`" + `,
		` + "`" + `{"error":"must be at most 5 characters","field":"note"}` + "`" + `,
		` + "`" + `{"error":"must be an integer","field":"tag"}` + "`" + `,
		` + "`" + `{"error":"forbidden"}` + "`" + `,
		` + "`" + `{"Page":3,"Q":"x"}` + "`" + `,
		` + "`" + `{"error":"must be at most 9","field":"page"}` + "`" + `,
		` + "`" + `{"Page":0,"Q":""}` + "`" + `,
		` + "`" + `{"error":"is required","field":"photo"}` + "`" + `,
		` + "`" + `{"Caption":"home","Photo":"photoa.jpg","Size":10,"Extras":2}` + "`" + `,
		` + "`" + `{"error":"is required","field":"photo"}` + "`" + `,
		` + "`" + `{"error":"must be at most 2 files","field":"extra"}` + "`" + `,
	} {
		if bodies[i] != want {
			t.Errorf("case %d: %s, want %s", i, bodies[i], want)
		}
	}
	if !strings.Contains(bodies[12], "too large") || bodies[13] != ` + "`" + `{"Caption":"","Photo":"photoa.jpg","Size":2097152,"Extras":0}` + "`" + ` || !strings.Contains(bodies[14], "too large") {
		t.Errorf("limits: %s | %s | %s", bodies[12], bodies[13], bodies[14])
	}
}
`

func TestGenerateEmbedded(t *testing.T) {
	routerDir, _ := filepath.Abs("..")
	mod := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":                    "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch/router v0.0.0\n\nreplace github.com/fletchhq/fletch/router => " + routerDir + "\n",
		"web/web.go":                webGo,
		"contacts/contacts.go":      contactsGo,
		"contacts/contacts_test.go": contactsTest,
	} {
		p := filepath.Join(mod, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"web", "contacts"} {
		if _, err := Generate(filepath.Join(mod, d)); err != nil {
			t.Fatal(err)
		}
	}
	src, err := os.ReadFile(filepath.Join(mod, "contacts", "contacts_bind.go"))
	if err != nil {
		t.Fatal(err)
	}
	code := string(src)
	for _, want := range []string{
		"func (in *Walkthrough) Bind(",
		"func (in *Nested) Bind(",
		"func (in *EditContact) Bind(",
		"func (in *Paged) Bind(",
		"if in.Paging == nil {\n\t\tin.Paging = new(web.Paging)\n\t}",
		"func (in *BigUpload) Bind(",
		"c.ParseFormLimit(in.MaxFormBytes())",
		`c.FormFile("photo")`,
		`c.FormFiles("extra")`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %q in:\n%s", want, code)
		}
	}
	for _, bad := range []string{"func (in *EditContactRef)"} {
		if strings.Contains(code, bad) {
			t.Errorf("generated %q:\n%s", bad, code)
		}
	}
	if strings.Count(code, `"first"`) != 1 {
		t.Errorf("form first must bind once, to Alt:\n%s", code)
	}
	cmd := exec.Command("go", "test", "-count=1", "./...")
	cmd.Dir = mod
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, code)
	}
}

func TestGenerateRejectsBadEmbeddedAndFileFields(t *testing.T) {
	for src, want := range map[string]string{
		"package a\n\ntype in struct{ N int `form:\"n\"` }\n\ntype X struct {\n\tPublic\n\t*in\n}\n":                                          "promoted through unexported embedded pointer *in",
		"package a\n\nimport \"mime/multipart\"\n\ntype X struct {\n\tPublic\n\tF *multipart.FileHeader `query:\"f\"`\n}\n":                   "unsupported query type *multipart.FileHeader",
		"package a\n\nimport \"mime/multipart\"\n\ntype X struct {\n\tPublic\n\tF *multipart.FileHeader `form:\"f\" validate:\"max=1\"`\n}\n": "validate max is not supported",
		"package a\n\nimport \"mime/multipart\"\n\ntype X struct {\n\tPublic\n\tF []*multipart.FileHeader `form:\"f,trim\"`\n}\n":             "trim needs a string field",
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
