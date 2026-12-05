package router

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type signupIn struct {
	Public
	Email string `json:"email" validate:"required,min=5"`
	Name  string `json:"name" validate:"required,max=8"`
}

func (in *signupIn) Bind(c *Ctx) error { return BindStruct(c, in) }

type signupForm struct {
	Public
	FormErrors
	Email string `form:"email" validate:"required"`
	Plan  string `form:"plan" validate:"oneof=free pro"`
}

func (in *signupForm) Bind(c *Ctx) error { return BindStruct(c, in) }

type gatedIn struct {
	Email string `json:"email" validate:"required"`
}

func (in *gatedIn) Bind(c *Ctx) error                   { return BindStruct(c, in) }
func (in *gatedIn) Authorize(ctx context.Context) error { return errors.New("no") }

func precog(h http.Handler, method, target, ctype, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func precogErrors(t *testing.T, rec *httptest.ResponseRecorder) map[string][]string {
	t.Helper()
	var body PrecognitionErrors
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("422 body %q: %v", rec.Body.String(), err)
	}
	if body.Message == "" {
		t.Errorf("422 body has no message: %s", rec.Body.String())
	}
	return body.Errors
}

func wantPrecogHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Header().Get("Precognition") != "true" || rec.Header().Get("Vary") != "Precognition" {
		t.Errorf("headers = %v, want Precognition: true and Vary: Precognition", rec.Header())
	}
}

func signupRouter(calls *int) *Router {
	r := New()
	PostJSON(r, "", "/signup", func(c *Ctx, in *signupIn) (string, error) {
		*calls++
		return "created", nil
	})
	return r
}

func TestPrecognitionTypedJSONRoute(t *testing.T) {
	calls := 0
	r := signupRouter(&calls)
	on := map[string]string{"Precognition": "true"}

	rec := precog(r, "POST", "/signup", "application/json", `{"email":"x","name":"far too long"}`, on)
	if rec.Code != http.StatusUnprocessableEntity || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("invalid: %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	wantPrecogHeaders(t, rec)
	if rec.Header().Get("Precognition-Success") != "" {
		t.Error("422 carries Precognition-Success")
	}
	errs := precogErrors(t, rec)
	if len(errs) != 2 || errs["email"][0] != "must be at least 5 characters" || errs["name"][0] != "must be at most 8 characters" {
		t.Errorf("errors = %v", errs)
	}

	rec = precog(r, "POST", "/signup", "application/json", `{"email":"a@b.co","name":"ann"}`, on)
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 || rec.Header().Get("Precognition-Success") != "true" {
		t.Fatalf("valid: %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
	wantPrecogHeaders(t, rec)

	if calls != 0 {
		t.Fatalf("handler ran %d times for Precognition requests", calls)
	}
	if rec := precog(r, "POST", "/signup", "application/json", `{"email":"a@b.co","name":"ann"}`, nil); rec.Code != 200 || calls != 1 {
		t.Fatalf("plain request: %d, calls %d", rec.Code, calls)
	}
	if rec := precog(r, "POST", "/signup", "application/json", `{}`, map[string]string{"Precognition": "false"}); rec.Code != http.StatusBadRequest || rec.Header().Get("Precognition") != "" {
		t.Fatalf("Precognition: false is a plain request: %d %v", rec.Code, rec.Header())
	}
}

func TestPrecognitionValidateOnly(t *testing.T) {
	calls := 0
	r := signupRouter(&calls)
	body := `{"email":"x","name":"far too long"}`
	for _, tc := range []struct {
		only string
		want []string
	}{
		{"email", []string{"email"}},
		{"EMAIL", []string{"email"}},
		{" name , email ", []string{"email", "name"}},
		{"name,unknown", []string{"name"}},
	} {
		rec := precog(r, "POST", "/signup", "application/json", body, map[string]string{"Precognition": "true", "Precognition-Validate-Only": tc.only})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%q: status %d", tc.only, rec.Code)
			continue
		}
		errs := precogErrors(t, rec)
		if len(errs) != len(tc.want) {
			t.Errorf("%q: errors %v, want fields %v", tc.only, errs, tc.want)
		}
		for _, f := range tc.want {
			if len(errs[f]) == 0 {
				t.Errorf("%q: no error for %s in %v", tc.only, f, errs)
			}
		}
	}
	rec := precog(r, "POST", "/signup", "application/json", `{"email":"a@b.co","name":"far too long"}`, map[string]string{"Precognition": "true", "Precognition-Validate-Only": "email"})
	if rec.Code != http.StatusNoContent || rec.Header().Get("Precognition-Success") != "true" {
		t.Fatalf("valid field with another invalid: %d %s", rec.Code, rec.Body.String())
	}
	if calls != 0 {
		t.Fatalf("handler ran %d times", calls)
	}
}

func TestPrecognitionRunsMiddlewareAndAuthorize(t *testing.T) {
	r := New()
	mw := 0
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mw++
			next.ServeHTTP(w, req)
		})
	})
	calls := 0
	PostJSON(r, "", "/gated", func(*Ctx, *gatedIn) (string, error) { calls++; return "", nil })
	rec := precog(r, "POST", "/gated", "application/json", `{}`, map[string]string{"Precognition": "true"})
	if rec.Code != http.StatusForbidden || mw != 1 || calls != 0 {
		t.Fatalf("status %d, middleware %d, handler %d", rec.Code, mw, calls)
	}
	wantPrecogHeaders(t, rec)
}

func TestPrecognitionMalformedBodyIsNotAValidationAnswer(t *testing.T) {
	calls := 0
	r := signupRouter(&calls)
	rec := precog(r, "POST", "/signup", "application/json", `{"email":`, map[string]string{"Precognition": "true"})
	if rec.Code != http.StatusBadRequest || calls != 0 {
		t.Fatalf("status %d, calls %d, body %s", rec.Code, calls, rec.Body.String())
	}
	wantPrecogHeaders(t, rec)
}

func TestPrecognitionFormRoute(t *testing.T) {
	r := New()
	calls := 0
	PostForm(r, "", "/signup", func(*Ctx, *signupForm) (*PageResult, error) { calls++; return nil, nil })
	form := url.Values{"email": {""}, "plan": {"gold"}}.Encode()
	rec := precog(r, "POST", "/signup", "application/x-www-form-urlencoded", form, map[string]string{"Precognition": "true"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if errs := precogErrors(t, rec); errs["email"][0] != "is required" || errs["plan"][0] != "must be one of free, pro" {
		t.Errorf("errors = %v", errs)
	}
	rec = precog(r, "POST", "/signup", "application/x-www-form-urlencoded", form, map[string]string{"Precognition": "true", "Precognition-Validate-Only": "nothing"})
	if rec.Code != http.StatusNoContent || calls != 0 {
		t.Fatalf("filtered to no field: %d, calls %d", rec.Code, calls)
	}
}

func TestPrecognitionPlainHandler(t *testing.T) {
	r := New()
	created := 0
	r.Handle("POST", "/plain", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var in signupIn
		errs, err := BindRequestErrors(req, &in)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if IsPrecognition(req) {
			_ = PrecognitionRespond(w, req, errs)
			return
		}
		created++
	}))
	rec := precog(r, "POST", "/plain", "application/json", `{"email":"x","name":"far too long"}`, map[string]string{"Precognition": "true", "Precognition-Validate-Only": "name"})
	if rec.Code != http.StatusUnprocessableEntity || created != 0 {
		t.Fatalf("status %d, created %d", rec.Code, created)
	}
	wantPrecogHeaders(t, rec)
	if errs := precogErrors(t, rec); len(errs) != 1 || len(errs["name"]) != 1 {
		t.Errorf("errors = %v", errs)
	}
	rec = precog(r, "POST", "/plain", "application/json", `{"email":"a@b.co","name":"ann"}`, map[string]string{"Precognition": "true"})
	if rec.Code != http.StatusNoContent || rec.Header().Get("Precognition-Success") != "true" {
		t.Fatalf("valid: %d", rec.Code)
	}
	if rec = precog(r, "POST", "/plain", "application/json", `{"email":`, map[string]string{"Precognition": "true"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed: %d", rec.Code)
	}
}

func TestBindRequestErrorsCollectsEveryField(t *testing.T) {
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{}`))
	var in signupIn
	errs, err := BindRequestErrors(req, &in)
	if err != nil || len(errs) != 2 || errs[0].Field != "email" || errs[1].Field != "name" {
		t.Fatalf("errs %v, err %v", errs, err)
	}
	if err := BindRequest(httptest.NewRequest("POST", "/", strings.NewReader(`{}`)), &in); err == nil {
		t.Fatal("BindRequest passed an invalid body")
	}
	if _, err := BindRequestErrors(req, in); err == nil {
		t.Fatal("a non-pointer dst passed")
	}
}

func TestPrecognitionVary(t *testing.T) {
	h := PrecognitionVary(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if IsPrecognition(r) {
			_ = PrecognitionRespond(w, r, nil)
			return
		}
		w.WriteHeader(200)
	}))
	rec := precog(h, "GET", "/", "", "", nil)
	if got := rec.Header().Values("Vary"); len(got) != 1 || got[0] != "Precognition" {
		t.Fatalf("plain Vary = %v", got)
	}
	rec = precog(h, "GET", "/", "", "", map[string]string{"Precognition": "TRUE"})
	if got := rec.Header().Values("Vary"); rec.Code != 204 || len(got) != 1 {
		t.Fatalf("precognition: %d, Vary = %v", rec.Code, got)
	}
}

// headerFake is a fakeExchange that reads request headers itself, as
// httpengine.Context does.
type headerFake struct {
	*fakeExchange
	reqHeaders http.Header
}

func (f *headerFake) Header(name string) []byte {
	if v := f.reqHeaders.Get(name); v != "" {
		return []byte(v)
	}
	return nil
}

func TestPrecognitionServeFast(t *testing.T) {
	r := New()
	calls := 0
	GetJSON(r, "", "/check", func(*Ctx, *fastIn) (string, error) { calls++; return "ok", nil })
	x := &headerFake{fakeExchange: newFake("GET", "/check?n=1"), reqHeaders: http.Header{"Precognition": {"true"}}}
	if !r.ServeFast(x, nil) {
		t.Fatal("not served fast")
	}
	if calls != 0 || x.rec == nil || x.rec.Code != http.StatusNoContent || x.rec.Header().Get("Precognition-Success") != "true" {
		t.Fatalf("calls %d, rec %+v", calls, x.rec)
	}
	plain := &headerFake{fakeExchange: newFake("GET", "/check?n=1"), reqHeaders: http.Header{}}
	if !r.ServeFast(plain, nil) || calls != 1 || plain.built {
		t.Fatalf("plain fast request: calls %d, built request %v", calls, plain.built)
	}
}
