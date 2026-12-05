package router

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

type signedIn struct{}

func (signedIn) Authorize(ctx context.Context) error {
	if ctx.Value(signedInKey{}) == nil {
		return errors.New("sign in")
	}
	return nil
}

type signedInKey struct{}

type ContactFields struct {
	First string `form:"first,trim" validate:"required"`
	Email string `form:"email" validate:"required"`
	Phone string `form:"phone" validate:"required"`
	Tags  []int  `form:"tag"`
}

type contactNote struct {
	Note string `form:"note" validate:"max=5"`
}

type Paging struct {
	Page int `query:"page"`
}

type editContact struct {
	signedIn
	FormErrors
	ContactFields
	contactNote
	*Paging
	ID    int64  `path:"id"`
	Email string `form:"email_override"`
	Alt   string `form:"first"`
}

func (in *editContact) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestBindStructEmbeddedFields(t *testing.T) {
	r := New()
	var seen *editContact
	PostForm(r, "", "/contacts/{id}", func(c *Ctx, in *editContact) (*PageResult, error) {
		seen = in
		if !in.Valid() {
			return Page(html("form")), nil
		}
		return SeeOther("/"), nil
	})
	serve := func(target string, form url.Values, signed bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", target, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if signed {
			req = req.WithContext(context.WithValue(req.Context(), signedInKey{}, 1))
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	if rec := serve("/contacts/4", url.Values{"first": {"Ann"}}, false); rec.Code != http.StatusForbidden {
		t.Fatalf("promoted Authorize did not run: %d", rec.Code)
	}
	rec := serve("/contacts/4?page=2", url.Values{"first": {" Ann "}, "email": {"a@b.c"}, "phone": {"555"}, "email_override": {"o@b.c"}, "tag": {"1", "2"}, "note": {"hi"}}, true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("valid post: %d %q %v", rec.Code, rec.Body.String(), seen.Errors())
	}
	if seen.ID != 4 || seen.Phone != "555" || seen.Email != "o@b.c" || seen.Note != "hi" || len(seen.Tags) != 2 || seen.Paging == nil || seen.Page != 2 {
		t.Fatalf("embedded fields: %+v %+v", seen.ContactFields, seen)
	}
	if seen.ContactFields.Email != "" {
		t.Fatalf("outer Email must hide ContactFields.Email: %q", seen.ContactFields.Email)
	}
	if seen.Alt != " Ann " || seen.First != "" {
		t.Fatalf("outer form:\"first\" must hide the embedded one: Alt=%q First=%q", seen.Alt, seen.First)
	}

	rec = serve("/contacts/4", url.Values{"note": {"too long"}, "tag": {"x"}}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid post: %d", rec.Code)
	}
	for f, msg := range map[string]string{"phone": "is required", "email": "", "first": "", "note": "must be at most 5 characters", "tag": "must be an integer"} {
		if got := seen.FieldError(f); got != msg {
			t.Errorf("FieldError(%q) = %q, want %q", f, got, msg)
		}
	}
}

type fileUploadIn struct {
	Public
	FormErrors
	Title  string                  `form:"title"`
	Photo  *multipart.FileHeader   `form:"photo" validate:"required"`
	Extras []*multipart.FileHeader `form:"extra" validate:"max=2"`
}

func (in *fileUploadIn) Bind(c *Ctx) error { return BindStruct(c, in) }

type bigFileUploadIn struct{ fileUploadIn }

func (bigFileUploadIn) MaxFormBytes() int64 { return 4 << 20 }

func (in *bigFileUploadIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func multipartFiles(t *testing.T, fields map[string]string, files map[string][]int) (string, *bytes.Buffer) {
	t.Helper()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("mw.WriteField: %v", err)
		}
	}
	for name, sizes := range files {
		for i, n := range sizes {
			fw, err := mw.CreateFormFile(name, name+string(rune('a'+i))+".jpg")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = fw.Write(bytes.Repeat([]byte{'x'}, n))
		}
	}
	mw.Close()
	return mw.FormDataContentType(), &b
}

func TestBindStructMultipartFiles(t *testing.T) {
	r := New()
	var seen *fileUploadIn
	handle := func(c *Ctx, in *fileUploadIn) (*PageResult, error) {
		seen = in
		if !in.Valid() {
			return Page(html("form")), nil
		}
		f, err := in.Photo.Open()
		if err != nil {
			return nil, err
		}
		defer f.Close()
		n, _ := io.Copy(io.Discard, f)
		return Page(html(in.Title + ":" + in.Photo.Filename + ":" + itoa(n) + ":" + itoa(int64(len(in.Extras))))), nil
	}
	PostForm(r, "", "/u", handle)
	PostForm(r, "", "/big", func(c *Ctx, in *bigFileUploadIn) (*PageResult, error) { return handle(c, &in.fileUploadIn) })
	post := func(path, ct string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, body)
		req.Header.Set("Content-Type", ct)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	ct, body := multipartFiles(t, map[string]string{"title": "home"}, map[string][]int{"photo": {10}, "extra": {1, 2}})
	if rec := post("/u", ct, body); rec.Code != http.StatusOK || rec.Body.String() != "home:photoa.jpg:10:2" {
		t.Fatalf("single and multi: %d %q", rec.Code, rec.Body.String())
	}

	ct, body = multipartFiles(t, map[string]string{"title": "home"}, map[string][]int{"extra": {1, 1, 1}})
	if rec := post("/u", ct, body); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing file: %d", rec.Code)
	}
	if seen.Photo != nil || seen.FieldError("photo") != "is required" || seen.FieldError("extra") != "must be at most 2 files" {
		t.Fatalf("file errors: %v", seen.Errors())
	}

	if rec := post("/u", "application/x-www-form-urlencoded", strings.NewReader("title=x")); rec.Code != http.StatusUnprocessableEntity || seen.Title != "x" || seen.Photo != nil || seen.Extras != nil {
		t.Fatalf("urlencoded: %d %+v", rec.Code, seen)
	}

	ct, body = multipartFiles(t, nil, map[string][]int{"photo": {2 << 20}})
	if rec := post("/u", ct, body); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(seen.Errors()[0].Msg, "too large") {
		t.Fatalf("default limit: %d %v", rec.Code, seen.Errors())
	}
	ct, body = multipartFiles(t, nil, map[string][]int{"photo": {2 << 20}})
	if rec := post("/big", ct, body); rec.Code != http.StatusOK || rec.Body.String() != ":photoa.jpg:2097152:0" {
		t.Fatalf("MaxFormBytes: %d %q", rec.Code, rec.Body.String())
	}
	ct, body = multipartFiles(t, nil, map[string][]int{"photo": {5 << 20}})
	if rec := post("/big", ct, body); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("over MaxFormBytes: %d", rec.Code)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestBindStructRejectsBadFileFields(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want string
	}{
		{&struct {
			F *multipart.FileHeader `query:"f"`
		}{}, "unsupported query type"},
		{&struct {
			F *multipart.FileHeader `form:"f" validate:"max=1"`
		}{}, "validate max is not supported"},
		{&struct {
			F []*multipart.FileHeader `form:"f,trim"`
		}{}, "trim needs a string field"},
	} {
		req := httptest.NewRequest("POST", "/", nil)
		if err := BindRequest(req, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%T: %v, want %q", tc.in, err, tc.want)
		}
	}
}
