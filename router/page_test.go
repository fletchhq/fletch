package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func html(s string) Renderer {
	return RenderFunc(func(_ context.Context, w io.Writer) error {
		_, err := io.WriteString(w, s)
		return err
	})
}

func postForm(h http.Handler, target string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type inviteIn struct {
	Public
	Token string `path:"token"`
}

func (in *inviteIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestGetPageStatusAndHeaders(t *testing.T) {
	r := New()
	GetPage(r, "invite", "/invite/{token}", func(c *Ctx, in *inviteIn) (*PageResult, error) {
		switch in.Token {
		case "used":
			return Page(html("<p>used</p>")).WithStatus(http.StatusGone).
				WithHeader("Cache-Control", "no-store").WithHeader("X-Robots-Tag", "noindex"), nil
		case "missing":
			return nil, &StatusError{Status: http.StatusNotFound, Message: "no such invite"}
		case "boom":
			return nil, errors.New("database password is hunter2")
		case "badrender":
			return Page(RenderFunc(func(context.Context, io.Writer) error { return errors.New("x") })), nil
		case "empty":
			return nil, nil
		case "go":
			return Redirect("/login", http.StatusFound), nil
		}
		return Page(html("<p>" + in.Token + "</p>")), nil
	})

	rec := do(r, "GET", "/invite/abc")
	if rec.Code != 200 || rec.Body.String() != "<p>abc</p>" || rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("ok page: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = do(r, "GET", "/invite/used")
	if rec.Code != http.StatusGone || rec.Header().Get("Cache-Control") != "no-store" ||
		rec.Header().Get("X-Robots-Tag") != "noindex" || rec.Body.String() != "<p>used</p>" {
		t.Fatalf("gone page: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = do(r, "GET", "/invite/missing")
	if rec.Code != 404 || strings.TrimSpace(rec.Body.String()) != "no such invite" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("404: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = do(r, "GET", "/invite/boom")
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "hunter2") {
		t.Fatalf("500: %d %q", rec.Code, rec.Body.String())
	}
	if rec = do(r, "GET", "/invite/badrender"); rec.Code != 500 {
		t.Fatalf("render error: %d", rec.Code)
	}
	if rec = do(r, "GET", "/invite/empty"); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("nil page: %d %q", rec.Code, rec.Body.String())
	}
	if rec = do(r, "GET", "/invite/go"); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
		t.Fatalf("redirect: %d %v", rec.Code, rec.Header())
	}
	if rt := r.RouteTable()[0]; rt.Kind != "html" || rt.Output != "*router.PageResult" {
		t.Fatalf("route table: %+v", rt)
	}
}

type feedbackIn struct {
	FormErrors
	Token   string   `path:"token"`
	Rating  int      `form:"rating" validate:"required,min=1,max=5"`
	Comment string   `form:"comment" validate:"max=10"`
	Topics  []string `form:"topic" validate:"max=2"`
	authed  bool
}

func (in *feedbackIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func (in *feedbackIn) Authorize(context.Context) error {
	in.authed = true
	if in.Token == "revoked" {
		return &StatusError{Status: http.StatusGone}
	}
	return nil
}

func TestPostFormReRendersOnBindErrors(t *testing.T) {
	r := New()
	var seen *feedbackIn
	PostForm(r, "", "/f/{token}", func(c *Ctx, in *feedbackIn) (*PageResult, error) {
		seen = in
		if !in.Valid() {
			msg := fmt.Sprintf("rating=%s|comment=%s|topic=%s", in.FieldError("rating"), in.FieldError("comment"), in.FieldError("topic"))
			return Page(html(msg)).WithStatus(http.StatusUnprocessableEntity), nil
		}
		return SeeOther("/f/" + in.Token + "/thanks"), nil
	})

	rec := postForm(r, "/f/tok", url.Values{"rating": {"4"}, "topic": {"a", "b"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/f/tok/thanks" {
		t.Fatalf("good post: %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
	if !reflect.DeepEqual(seen.Topics, []string{"a", "b"}) {
		t.Fatalf("topics = %v", seen.Topics)
	}

	rec = postForm(r, "/f/tok", url.Values{"rating": {"x"}, "comment": {"far too long a comment"}, "topic": {"a", "b", "c"}})
	want := "rating=must be an integer|comment=must be at most 10 characters|topic=must be at most 2 values"
	if rec.Code != http.StatusUnprocessableEntity || rec.Body.String() != want {
		t.Fatalf("bad post: %d %q", rec.Code, rec.Body.String())
	}
	if seen.Token != "tok" || !seen.authed || len(seen.Errors()) != 3 {
		t.Fatalf("input after bad post: %+v", seen)
	}

	rec = postForm(r, "/f/revoked", url.Values{"rating": {"x"}})
	if rec.Code != http.StatusGone {
		t.Fatalf("Authorize must still run on a bind error: %d", rec.Code)
	}
}

type plainFormIn struct {
	Public
	Name string `form:"name" validate:"required"`
}

func (in *plainFormIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestPostFormWithoutFormErrorsAnswersText(t *testing.T) {
	r := New()
	PostForm(r, "", "/p", func(c *Ctx, in *plainFormIn) (*PageResult, error) { return SeeOther("/"), nil })
	rec := postForm(r, "/p", url.Values{})
	if rec.Code != 400 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") ||
		strings.TrimSpace(rec.Body.String()) != "name: is required" {
		t.Fatalf("%d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
}

func TestFormRouteMethodsAndAuthorize(t *testing.T) {
	r := New()
	ok := func(c *Ctx, in *denyInput) (*PageResult, error) { return SeeOther("/done"), nil }
	PutForm(r, "", "/x", ok)
	PatchForm(r, "", "/x", ok)
	DeleteForm(r, "", "/x", ok)
	for _, m := range []string{"PUT", "PATCH", "DELETE"} {
		if rec := do(r, m, "/x?name=root"); rec.Code != http.StatusSeeOther {
			t.Errorf("%s allowed: %d", m, rec.Code)
		}
		rec := do(r, m, "/x?name=bob")
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "not allowed") {
			t.Errorf("%s denied: %d %q", m, rec.Code, rec.Body.String())
		}
	}
}

func TestPageSetCookieKeepsMiddlewareCookies(t *testing.T) {
	r := New()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Add("Set-Cookie", "session=1")
			w.Header().Set("Cache-Control", "public")
			next.ServeHTTP(w, req)
		})
	})
	GetPage(r, "", "/c", func(c *Ctx, in *publicIn) (*PageResult, error) {
		return Page(html("x")).WithHeader("Set-Cookie", "flash=1").WithHeader("Cache-Control", "no-store"), nil
	})
	rec := do(r, "GET", "/c")
	if got := rec.Header().Values("Set-Cookie"); !reflect.DeepEqual(got, []string{"session=1", "flash=1"}) {
		t.Fatalf("Set-Cookie = %v", got)
	}
	if got := rec.Header().Values("Cache-Control"); !reflect.DeepEqual(got, []string{"no-store"}) {
		t.Fatalf("Cache-Control = %v", got)
	}
}

func TestStatusErrorUnwrapAndStatus(t *testing.T) {
	err := fmt.Errorf("mount: %w", &StatusError{Status: http.StatusGone, Err: fs.ErrNotExist})
	var hs interface{ HTTPStatus() int }
	if !errors.As(err, &hs) || hs.HTTPStatus() != http.StatusGone {
		t.Fatal("HTTPStatus not found through wrapping")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("Unwrap does not reach Err")
	}
	if got := (&StatusError{Status: 404}).Error(); got != "Not Found" {
		t.Fatalf("Error() = %q", got)
	}
	if got := (&StatusError{Status: 404, Message: "gone fishing", Err: fs.ErrNotExist}).Error(); got != "gone fishing" {
		t.Fatalf("Error() = %q", got)
	}
}

type sliceIn struct {
	Public
	IDs    []int64   `form:"photo_ids" validate:"required"`
	Tags   []string  `form:"tag"`
	Ns     []int     `form:"n"`
	Scores []float64 `form:"score"`
	Flags  []bool    `form:"flag"`
	Page   []int     `query:"page"`
}

func (in *sliceIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestSliceFormBinding(t *testing.T) {
	r := New()
	var got sliceIn
	PostForm(r, "", "/order", func(c *Ctx, in *sliceIn) (*PageResult, error) {
		got = *in
		return SeeOther("/"), nil
	})
	rec := postForm(r, "/order?page=1&page=2", url.Values{
		"photo_ids": {"3", "9", "27"}, "tag": {"a", "b"}, "n": {"1", "-2"},
		"score": {"1.5", "2"}, "flag": {"true", "false", "1"},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("%d %q", rec.Code, rec.Body.String())
	}
	want := sliceIn{IDs: []int64{3, 9, 27}, Tags: []string{"a", "b"}, Ns: []int{1, -2},
		Scores: []float64{1.5, 2}, Flags: []bool{true, false, true}, Page: []int{1, 2}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if rec := postForm(r, "/order", url.Values{"photo_ids": {"3", "x"}}); rec.Code != 400 ||
		strings.TrimSpace(rec.Body.String()) != "photo_ids: must be an integer" {
		t.Fatalf("bad slice: %d %q", rec.Code, rec.Body.String())
	}
}

type reqIn struct {
	Listing int64   `path:"listing"`
	IDs     []int64 `form:"photo_ids" validate:"required"`
	Note    string  `query:"note"`
}

func TestBindRequestFromPlainHandler(t *testing.T) {
	r := New()
	var got reqIn
	var gotErr error
	r.Handle("POST", "/listings/{listing}/photos", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got, gotErr = BindRequestAs[reqIn](req)
	}))
	postForm(r, "/listings/12/photos?note=hi", url.Values{"photo_ids": {"5", "6"}})
	if gotErr != nil || !reflect.DeepEqual(got, reqIn{Listing: 12, IDs: []int64{5, 6}, Note: "hi"}) {
		t.Fatalf("got %+v, %v", got, gotErr)
	}
	postForm(r, "/listings/12/photos", url.Values{})
	var be *BindError
	if !errors.As(gotErr, &be) || be.Field != "photo_ids" {
		t.Fatalf("missing ids: %v", gotErr)
	}
	if err := BindRequest(httptest.NewRequest("GET", "/", nil), reqIn{}); err == nil {
		t.Fatal("BindRequest must reject a non-pointer")
	}
}

type uploadIn struct {
	Public
	Title string `form:"title"`
	size  int64
}

func (in *uploadIn) Bind(c *Ctx) error {
	if err := c.ParseFormLimit(4 << 20); err != nil {
		return &BindError{Msg: err.Error()}
	}
	if _, h, err := c.Request().FormFile("file"); err == nil {
		in.size = h.Size
	}
	return BindStruct(c, in)
}

func multipartBody(t *testing.T, size int) (*bytes.Buffer, string) {
	t.Helper()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	if err := mw.WriteField("title", "house"); err != nil {
		t.Fatalf("mw.WriteField: %v", err)
	}
	fw, err := mw.CreateFormFile("file", "x.jpg")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(bytes.Repeat([]byte("a"), size))
	mw.Close()
	return &b, mw.FormDataContentType()
}

func TestParseFormLimit(t *testing.T) {
	r := New()
	var got *uploadIn
	PostForm(r, "", "/up", func(c *Ctx, in *uploadIn) (*PageResult, error) {
		got = in
		return SeeOther("/"), nil
	})
	PostForm(r, "", "/small", func(c *Ctx, in *plainFormIn) (*PageResult, error) { return SeeOther("/"), nil })

	body, ct := multipartBody(t, 2<<20)
	req := httptest.NewRequest("POST", "/up", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || got.Title != "house" || got.size != 2<<20 {
		t.Fatalf("2 MiB upload: %d %q %+v", rec.Code, rec.Body.String(), got)
	}

	body, ct = multipartBody(t, 2<<20)
	req = httptest.NewRequest("POST", "/small", body)
	req.Header.Set("Content-Type", ct)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("default 1 MiB limit: %d", rec.Code)
	}
}

func TestDeleteFormBindsTheBody(t *testing.T) {
	r := New()
	var got string
	DeleteForm(r, "", "/items", func(c *Ctx, in *plainFormIn) (*PageResult, error) {
		got = in.Name
		return SeeOther("/"), nil
	})
	send := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("DELETE", "/items?q=1", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	if rec := send("name=widget"); rec.Code != http.StatusSeeOther || got != "widget" {
		t.Fatalf("DELETE form: %d %q, bound %q", rec.Code, rec.Body.String(), got)
	}
	got = ""
	if rec := send("name=" + strings.Repeat("x", 2<<20)); rec.Code != 400 || got != "" {
		t.Fatalf("oversized DELETE form: %d, bound %d bytes", rec.Code, len(got))
	}
	if rec := send("name=%zz"); rec.Code != 400 {
		t.Fatalf("malformed DELETE form: %d", rec.Code)
	}
}

type validFieldIn struct {
	Public
	FormErrors
	Valid string `form:"valid"`
	Name  string `form:"name" validate:"required"`
}

func (in *validFieldIn) Bind(c *Ctx) error { return BindStruct(c, in) }

func TestPostFormValidFieldDoesNotBreakFormErrors(t *testing.T) {
	r := New()
	ran := false
	PostForm(r, "", "/v", func(c *Ctx, in *validFieldIn) (*PageResult, error) {
		ran = true
		return Page(html("name=" + in.FieldError("name"))), nil
	})
	rec := postForm(r, "/v", url.Values{"valid": {"yes"}})
	if !ran || rec.Code != http.StatusUnprocessableEntity || rec.Body.String() != "name=is required" {
		t.Fatalf("ran=%v %d %q", ran, rec.Code, rec.Body.String())
	}
}

func TestPostFormInvalidOverridesMiddlewareCacheControl(t *testing.T) {
	for _, tc := range []struct{ name, own, want string }{
		{"default", "", "no-store"},
		{"explicit", "private, max-age=0", "private, max-age=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New()
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					w.Header().Set("Cache-Control", "public, max-age=60")
					next.ServeHTTP(w, req)
				})
			})
			PostForm(r, "", "/f/{token}", func(c *Ctx, in *feedbackIn) (*PageResult, error) {
				p := Page(html("again"))
				if tc.own != "" {
					p.WithHeader("Cache-Control", tc.own)
				}
				return p, nil
			})
			rec := postForm(r, "/f/t", url.Values{"rating": {"x"}})
			if rec.Code != 422 || rec.Header().Get("Cache-Control") != tc.want {
				t.Fatalf("%d %v", rec.Code, rec.Header())
			}
		})
	}
}

func TestPostFormInvalidEmptyResultKeeps200(t *testing.T) {
	r := New()
	PostForm(r, "", "/f/{token}", func(c *Ctx, in *feedbackIn) (*PageResult, error) { return &PageResult{}, nil })
	rec := postForm(r, "/f/t", url.Values{"rating": {"x"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
}
