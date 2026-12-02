package auth_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/auth"
)

func csrfHandler(t *testing.T, opts ...auth.CSRFOption) (http.Handler, *string) {
	t.Helper()
	mw, err := auth.CSRF(secret, opts...)
	if err != nil {
		t.Fatal(err)
	}
	seen := new(string)
	return mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = auth.CSRFTokenFromRequest(r)
		w.WriteHeader(http.StatusNoContent)
	})), seen
}

func csrfStart(t *testing.T, h http.Handler, seen *string) (*http.Cookie, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/form", nil))
	cks := rec.Result().Cookies()
	if len(cks) != 1 || *seen == "" {
		t.Fatalf("cookies %v token %q", cks, *seen)
	}
	ck := cks[0]
	if !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteLaxMode || !strings.HasPrefix(ck.Value, *seen+".") {
		t.Fatalf("cookie = %+v", ck)
	}
	return ck, *seen
}

func post(h http.Handler, ck *http.Cookie, form url.Values, hdr map[string]string) int {
	r := httptest.NewRequest("POST", "/form", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	if ck != nil {
		r.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code
}

func TestCSRFSafeMethodsIssueAndReuseToken(t *testing.T) {
	h, seen := csrfHandler(t)
	ck, tok := csrfStart(t, h, seen)
	for _, m := range []string{"GET", "HEAD", "OPTIONS", "TRACE"} {
		r := httptest.NewRequest(m, "/", nil)
		r.AddCookie(ck)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusNoContent || *seen != tok || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("%s: code %d token %q cookies %v", m, rec.Code, *seen, rec.Result().Cookies())
		}
	}
}

func TestCSRFUnsafeMethods(t *testing.T) {
	h, seen := csrfHandler(t)
	ck, tok := csrfStart(t, h, seen)
	other, otherTok := csrfStart(t, h, seen)

	for name, c := range map[string]struct {
		ck   *http.Cookie
		form url.Values
		hdr  map[string]string
		want int
	}{
		"form field":      {ck, url.Values{"_csrf": {tok}}, nil, 204},
		"header":          {ck, nil, map[string]string{"X-CSRF-Token": tok}, 204},
		"missing token":   {ck, nil, nil, 403},
		"wrong token":     {ck, url.Values{"_csrf": {"nope"}}, nil, 403},
		"no cookie":       {nil, url.Values{"_csrf": {tok}}, nil, 403},
		"other sessions":  {ck, url.Values{"_csrf": {otherTok}}, nil, 403},
		"forged cookie":   {&http.Cookie{Name: "fletch_csrf", Value: "abc.def"}, url.Values{"_csrf": {"abc"}}, nil, 403},
		"unsigned cookie": {&http.Cookie{Name: "fletch_csrf", Value: other.Value[:strings.IndexByte(other.Value, '.')]}, url.Values{"_csrf": {otherTok}}, nil, 403},
	} {
		if got := post(h, c.ck, c.form, c.hdr); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
	for _, m := range []string{"PUT", "PATCH", "DELETE"} {
		r := httptest.NewRequest(m, "/", nil)
		r.AddCookie(ck)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != 403 {
			t.Errorf("%s without token: %d", m, rec.Code)
		}
	}
}

func TestCSRFOptions(t *testing.T) {
	var reason error
	h, seen := csrfHandler(t,
		auth.WithCSRFCookie("c"), auth.WithCSRFField("tok"), auth.WithCSRFHeader("X-T"),
		auth.WithCSRFSecure(false), auth.WithCSRFPath("/app"),
		auth.WithCSRFErrorHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reason = auth.CSRFError(r)
			http.Error(w, "nope", http.StatusTeapot)
		})),
		auth.WithCSRFContext(func(ctx context.Context, token string) context.Context {
			return context.WithValue(ctx, ctxMark{}, token)
		}),
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	ck := rec.Result().Cookies()[0]
	if ck.Name != "c" || ck.Secure || ck.Path != "/app" {
		t.Fatalf("cookie = %+v", ck)
	}
	if post(h, ck, url.Values{"tok": {*seen}}, nil) != 204 || post(h, ck, nil, map[string]string{"X-T": *seen}) != 204 {
		t.Fatal("custom field/header rejected")
	}
	if post(h, ck, url.Values{"_csrf": {*seen}}, nil) != http.StatusTeapot || !errors.Is(reason, auth.ErrCSRF) {
		t.Fatalf("default field accepted or reason = %v", reason)
	}
}

type ctxMark struct{}

func TestCSRFContextHook(t *testing.T) {
	var got any
	mw, _ := auth.CSRF(secret, auth.WithCSRFContext(func(ctx context.Context, tok string) context.Context {
		return context.WithValue(ctx, ctxMark{}, tok)
	}))
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Context().Value(ctxMark{}) }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if s, _ := got.(string); s == "" {
		t.Fatal("hook not called")
	}
}

func TestCSRFRejectsShortSecret(t *testing.T) {
	if _, err := auth.CSRF([]byte("short")); err == nil {
		t.Fatal("short secret accepted")
	}
}

func TestCSRFFormBodyLimit(t *testing.T) {
	big := strings.Repeat("x", 2<<20)
	for name, tc := range map[string]struct {
		opts []auth.CSRFOption
		want int
	}{
		"default 1 MiB": {nil, http.StatusRequestEntityTooLarge},
		"raised limit":  {[]auth.CSRFOption{auth.WithCSRFMaxBodyBytes(4 << 20)}, http.StatusNoContent},
	} {
		h, seen := csrfHandler(t, tc.opts...)
		ck, tok := csrfStart(t, h, seen)
		if got := post(h, ck, url.Values{"_csrf": {tok}, "blob": {big}}, nil); got != tc.want {
			t.Errorf("%s: urlencoded status = %d, want %d", name, got, tc.want)
		}
		var b strings.Builder
		b.WriteString("--B\r\nContent-Disposition: form-data; name=\"_csrf\"\r\n\r\n" + tok + "\r\n")
		b.WriteString("--B\r\nContent-Disposition: form-data; name=\"f\"; filename=\"f\"\r\n\r\n" + big + "\r\n--B--\r\n")
		r := httptest.NewRequest("POST", "/form", strings.NewReader(b.String()))
		r.Header.Set("Content-Type", "multipart/form-data; boundary=B")
		r.AddCookie(ck)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want {
			t.Errorf("%s: multipart status = %d, want %d", name, rec.Code, tc.want)
		}
	}
}

func TestCSRFMalformedFormRejected(t *testing.T) {
	h, seen := csrfHandler(t)
	ck, tok := csrfStart(t, h, seen)
	r := httptest.NewRequest("POST", "/form", strings.NewReader("_csrf="+tok+"&x=%zz"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(ck)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestCSRFHeaderLeavesBodyUnread(t *testing.T) {
	mw, err := auth.CSRF(secret)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.PostForm != nil {
			t.Error("CSRF parsed the body although the header carried the token")
		}
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	ck := rec.Result().Cookies()[0]
	tok := ck.Value[:strings.LastIndexByte(ck.Value, '.')]
	big := "blob=" + strings.Repeat("x", 2<<20)
	r := httptest.NewRequest("POST", "/upload", strings.NewReader(big))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-CSRF-Token", tok)
	r.AddCookie(ck)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNoContent || got != big {
		t.Fatalf("status %d, body len %d", rec.Code, len(got))
	}
}

func TestCSRFDeleteFormField(t *testing.T) {
	mw, err := auth.CSRF(secret)
	if err != nil {
		t.Fatal(err)
	}
	var name string
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.PostForm != nil {
			t.Error("CSRF parsed the urlencoded body instead of handing it on")
		}
		b, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(b))
		name = form.Get("name")
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	ck := rec.Result().Cookies()[0]
	tok := ck.Value[:strings.LastIndexByte(ck.Value, '.')]
	r := httptest.NewRequest("DELETE", "/items?x=1", strings.NewReader(url.Values{"_csrf": {tok}, "name": {"widget"}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(ck)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNoContent || name != "widget" {
		t.Fatalf("DELETE form: %d, name %q", rec.Code, name)
	}
}

func TestCSRFMultipartEpilogueCountsTowardLimit(t *testing.T) {
	h, seen := csrfHandler(t, auth.WithCSRFMaxBodyBytes(64<<10))
	ck, tok := csrfStart(t, h, seen)
	body := "--B\r\nContent-Disposition: form-data; name=\"_csrf\"\r\n\r\n" + tok + "\r\n--B--\r\n" +
		strings.Repeat("x", 128<<10)
	r := httptest.NewRequest("POST", "/form", strings.NewReader(body))
	r.Header.Set("Content-Type", "multipart/form-data; boundary=B")
	r.AddCookie(ck)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
}
