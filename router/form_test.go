package router

import (
	"net/http"
	"net/url"
	"reflect"
	"testing"
)

func TestParseBool(t *testing.T) {
	for _, s := range []string{"1", "t", "T", "true", "TRUE", "on", "On", "yes", "YES"} {
		if v, err := ParseBool(s); err != nil || !v {
			t.Errorf("ParseBool(%q) = %v, %v; want true", s, v, err)
		}
	}
	for _, s := range []string{"", "0", "f", "false", "False", "off", "OFF", "no", "No"} {
		if v, err := ParseBool(s); err != nil || v {
			t.Errorf("ParseBool(%q) = %v, %v; want false", s, v, err)
		}
	}
	for _, s := range []string{"2", "y", "checked", " on"} {
		if _, err := ParseBool(s); err == nil {
			t.Errorf("ParseBool(%q) must fail", s)
		}
	}
}

type settingsIn struct {
	FormErrors
	Public
	Notify   bool     `form:"notify"`
	Archived bool     `form:"archived"`
	Email    string   `form:"email,trim" validate:"required"`
	Name     string   `form:"name"`
	Age      int      `form:"age" validate:"omitempty,min=13"`
	TagIDs   []int64  `form:"tag_ids"`
	Labels   []string `form:"label,trim"`
	Page     int      `query:"page"`
	Verbose  bool     `query:"verbose"`
}

func (in *settingsIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestHTMLFormBinding(t *testing.T) {
	r := New()
	var seen *settingsIn
	PostForm(r, "", "/settings", func(c *Ctx, in *settingsIn) (*PageResult, error) {
		seen = in
		if !in.Valid() {
			return Page(html("form")), nil
		}
		return SeeOther("/settings"), nil
	})

	for _, tc := range []struct {
		name   string
		target string
		form   url.Values
		want   settingsIn
	}{
		{"absent checkbox is false", "/settings", url.Values{"email": {"a@b.c"}},
			settingsIn{Email: "a@b.c"}},
		{"checked without value sends on", "/settings", url.Values{"email": {"a@b.c"}, "notify": {"on"}},
			settingsIn{Email: "a@b.c", Notify: true}},
		{"hidden false then checked", "/settings", url.Values{"email": {"a@b.c"}, "notify": {"false", "true"}, "archived": {"0", "1"}},
			settingsIn{Email: "a@b.c", Notify: true, Archived: true}},
		{"hidden false alone", "/settings", url.Values{"email": {"a@b.c"}, "notify": {"false"}, "archived": {"0"}},
			settingsIn{Email: "a@b.c"}},
		{"yes, no and blank", "/settings?verbose=YES", url.Values{"email": {"a@b.c"}, "notify": {"no"}, "archived": {""}},
			settingsIn{Email: "a@b.c", Verbose: true}},
		{"trim and blank values", "/settings?page=", url.Values{"email": {"  a@b.c \n"}, "name": {" Ann "}, "age": {""},
			"tag_ids": {"", "3", "7"}, "label": {" x ", ""}},
			settingsIn{Email: "a@b.c", Name: " Ann ", TagIDs: []int64{3, 7}, Labels: []string{"x", ""}}},
	} {
		rec := postForm(r, tc.target, tc.form)
		if rec.Code != http.StatusSeeOther {
			t.Errorf("%s: %d %q %v", tc.name, rec.Code, rec.Body.String(), seen.Errors())
			continue
		}
		got := *seen
		got.FormErrors = FormErrors{}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}

func TestInvalidFormIsAnswered422(t *testing.T) {
	r := New()
	var seen *settingsIn
	PostForm(r, "", "/settings", func(c *Ctx, in *settingsIn) (*PageResult, error) {
		seen = in
		if in.Email == "taken@b.c" {
			in.AddError("email", "is taken")
		}
		if !in.Valid() {
			return Page(html("form")), nil
		}
		if in.Name == "keep" {
			return Page(html("ok")), nil
		}
		return SeeOther("/done"), nil
	})

	rec := postForm(r, "/settings", url.Values{"email": {"   "}, "notify": {"maybe"}, "age": {"9"}})
	if rec.Code != http.StatusUnprocessableEntity || rec.Header().Get("Cache-Control") != "no-store" || rec.Body.String() != "form" {
		t.Fatalf("invalid post: %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
	want := map[string]string{"email": "is required", "notify": "must be true or false", "age": "must be at least 13"}
	for f, msg := range want {
		if got := seen.FieldError(f); got != msg {
			t.Errorf("FieldError(%q) = %q, want %q", f, got, msg)
		}
	}
	if rec = postForm(r, "/settings", url.Values{"email": {"taken@b.c"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("AddError re-render: %d", rec.Code)
	}
	if rec = postForm(r, "/settings", url.Values{"email": {"a@b.c"}}); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/done" {
		t.Fatalf("valid post: %d %v", rec.Code, rec.Header())
	}
	if rec = postForm(r, "/settings", url.Values{"email": {"a@b.c"}, "name": {"keep"}}); rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "" {
		t.Fatalf("valid page: %d %v", rec.Code, rec.Header())
	}
}

func TestExplicitStatusWinsOverAuto422(t *testing.T) {
	r := New()
	PostForm(r, "", "/s", func(c *Ctx, in *settingsIn) (*PageResult, error) {
		return Page(html("x")).WithStatus(http.StatusBadRequest).WithHeader("Cache-Control", "private"), nil
	})
	PostForm(r, "", "/u", func(c *Ctx, in *settingsIn) (*PageResult, error) {
		return Page(html("x")).WithStatus(http.StatusUnprocessableEntity).WithHeader("Cache-Control", "private"), nil
	})
	if rec := postForm(r, "/s", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("explicit status: %d", rec.Code)
	}
	if rec := postForm(r, "/u", nil); rec.Header().Get("Cache-Control") != "private" {
		t.Fatalf("explicit Cache-Control: %v", rec.Header())
	}
}

type badTrimIn struct {
	Public
	N int `form:"n,trim"`
}

func (in *badTrimIn) Bind(c *Ctx) error { return BindStruct(c, in) }

type badOptIn struct {
	Public
	S string `query:"s,lower"`
}

func (in *badOptIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestFormTagOptionErrors(t *testing.T) {
	for _, reg := range []func(){
		func() { PostForm(New(), "", "/x", func(*Ctx, *badTrimIn) (*PageResult, error) { return nil, nil }) },
		func() { GetPage(New(), "", "/x", func(*Ctx, *badOptIn) (*PageResult, error) { return nil, nil }) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("registration must panic on a bad tag option")
				}
			}()
			reg()
		}()
	}
}
