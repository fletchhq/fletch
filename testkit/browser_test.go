package testkit_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/testkit"
)

func authRoutes(r *router.Router) {
	r.Handle(http.MethodPost, "/login", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = req.ParseForm()
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "u-" + req.PostFormValue("user"), Path: "/", Secure: true, HttpOnly: true})
		http.Redirect(w, req, "/me", http.StatusSeeOther)
	}))
	r.Handle(http.MethodGet, "/me", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := req.Cookie("sid")
		if err != nil {
			http.Error(w, "signed out", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "hello "+c.Value)
	}))
	r.Handle(http.MethodPost, "/upload", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := req.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		var out []string
		out = append(out, "title="+req.FormValue("title"))
		for _, fh := range req.MultipartForm.File["photos"] {
			f, _ := fh.Open()
			b, _ := io.ReadAll(f)
			f.Close()
			out = append(out, fh.Filename+":"+fh.Header.Get("Content-Type")+":"+string(b))
		}
		_, _ = io.WriteString(w, strings.Join(out, "|"))
	}))
}

func TestBrowserKeepsCookiesAndFollowsRedirects(t *testing.T) {
	tk := testkit.New(t, testkit.WithRoutes(authRoutes))
	if got := tk.Get("/me"); got.Status != http.StatusUnauthorized {
		t.Fatalf("a bare request is signed in: %d", got.Status)
	}
	b := tk.Browser()
	res := b.PostForm("/login", map[string]string{"user": "ann"})
	res.RequireStatus(200)
	if res.Text() != "hello u-ann" {
		t.Fatalf("login did not land on /me signed in: %q", res.Text())
	}
	if got := b.Get("/me").Text(); got != "hello u-ann" {
		t.Fatalf("cookie not kept: %q", got)
	}
	if b.Cookie("sid") != "u-ann" {
		t.Fatalf("Cookie(sid) = %q", b.Cookie("sid"))
	}
	if other := tk.Browser().Get("/me"); other.Status != http.StatusUnauthorized {
		t.Fatalf("a second browser shares cookies: %d", other.Status)
	}
}

func TestBrowserWithoutRedirects(t *testing.T) {
	tk := testkit.New(t, testkit.WithRoutes(authRoutes))
	b := tk.Browser().FollowRedirects(false)
	res := b.PostForm("/login", map[string]string{"user": "bo"})
	res.RequireStatus(http.StatusSeeOther)
	if res.Header.Get("Location") != "/me" {
		t.Fatalf("Location = %q", res.Header.Get("Location"))
	}
	if got := b.Get("/me").Text(); got != "hello u-bo" {
		t.Fatalf("cookie from the unfollowed redirect was lost: %q", got)
	}
}

func TestPostMultipartUploadsFields(t *testing.T) {
	tk := testkit.New(t, testkit.WithRoutes(authRoutes))
	files := []testkit.FilePart{
		{Field: "photos", Filename: "a.png", ContentType: "image/png", Body: []byte("AAA")},
		{Field: "photos", Filename: "b.bin", Body: []byte("BB")},
	}
	want := "title=Home|a.png:image/png:AAA|b.bin:application/octet-stream:BB"
	if got := tk.PostMultipart("/upload", map[string]string{"title": "Home"}, files...).RequireStatus(200).Text(); got != want {
		t.Fatalf("TK.PostMultipart = %q, want %q", got, want)
	}
	if got := tk.Browser().PostMultipart("/upload", map[string]string{"title": "Home"}, files...).RequireStatus(200).Text(); got != want {
		t.Fatalf("Browser.PostMultipart = %q, want %q", got, want)
	}
}

func TestNewForHandsFakesToTheAppConstructor(t *testing.T) {
	var seen testkit.Deps
	tk := testkit.NewFor(t, func(d testkit.Deps) (*fletch.App, error) {
		seen = d
		return fletch.New(append(d.Options(), fletch.WithRoutes(authRoutes))...), nil
	})
	if seen.Clock != tk.Clock || seen.Mailer != tk.Mail || seen.Sessions == nil || seen.Storage == nil {
		t.Fatalf("deps do not match the kit: %+v", seen)
	}
	tk.Get("/me").RequireStatus(http.StatusUnauthorized)
	b := tk.Browser()
	b.PostForm("/login", map[string]string{"user": "cy"}).RequireStatus(200)
}

func TestNewForBuildErrorFailsTheTest(t *testing.T) {
	ft := &fatalTB{TB: t}
	func() {
		defer func() { _ = recover() }()
		testkit.NewFor(ft, func(testkit.Deps) (*fletch.App, error) { return nil, io.ErrUnexpectedEOF })
	}()
	if !ft.failed {
		t.Fatal("a build error did not fail the test")
	}
}

type fatalTB struct {
	testing.TB
	failed bool
}

func (f *fatalTB) Fatalf(string, ...any) { f.failed = true; panic("fatal") }

func TestExpectCleanHTMLAndAttr(t *testing.T) {
	tk := newBoardKit(t)
	s := tk.Live("/board")
	s.Expect().Text("Count: 0")
	if strings.Contains(s.HTML(), "<h1>Count: 0</h1>") {
		t.Fatal("fixture no longer carries slot markers; the test proves nothing")
	}
	s.Expect().CleanHTML("<h1>Count: 0</h1>")
	s.Expect().CleanHTML(`<li class=`)
	s.Click("button#inc")
	s.Expect().CleanHTML("<h1>Count: 1</h1>")

	s.Expect().Attr("button#inc", "class", "btn primary")
	s.Expect().Attr("#inc", "data-f-click", "h0")
	s.Expect().Attr("form", "id", "new")
}
