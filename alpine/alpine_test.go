package alpine_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/alpine"
)

// The embedded builds are the unmodified cdn.min.js files of the npm
// packages at alpine.Version.
func TestEmbeddedBuildsArePinned(t *testing.T) {
	for file, want := range map[string]string{
		"dist/alpine-csp.min.js": "4f1fac7f289fcd8ef4d00f8d0d99a002afe0bcc98c8807bc585b0992bf7fc892",
		"dist/alpine.min.js":     "ec12bbfe1107631b4947819a300ba3a10d648ce440902b66e791f97c044c23fe",
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s sha256 = %s, want %s", file, got, want)
		}
		if !strings.Contains(string(b), `version:"`+alpine.Version+`"`) {
			t.Errorf("%s is not Alpine %s", file, alpine.Version)
		}
	}
	if lic, err := os.ReadFile("dist/LICENSE.md"); err != nil || !strings.Contains(string(lic), "MIT License") {
		t.Fatalf("dist/LICENSE.md: %v", err)
	}
}

var pathRE = regexp.MustCompile(`^/_fletch/alpine/(fletch|alpine-csp|alpine)\.[0-9a-f]{8}\.js$`)

func get(t *testing.T, h http.Handler, path string) (int, http.Header, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, rec.Header(), string(b)
}

func TestDefaultBundleServesPluginAndCSPBuildOnly(t *testing.T) {
	b := alpine.New()
	if b.Mode() != alpine.ModeCSP {
		t.Fatalf("mode = %s", b.Mode())
	}
	paths := b.Paths()
	if len(paths) != 2 {
		t.Fatalf("paths = %v", paths)
	}
	for _, p := range paths {
		if !pathRE.MatchString(p) {
			t.Errorf("path %q is not content-hashed under %s", p, alpine.Prefix)
		}
		code, hdr, body := get(t, b.Handler(), p)
		if code != 200 || hdr.Get("Content-Type") != "text/javascript; charset=utf-8" || !strings.Contains(hdr.Get("Cache-Control"), "immutable") || body == "" {
			t.Errorf("GET %s = %d %v (%d bytes)", p, code, hdr, len(body))
		}
	}
	_, _, csp := get(t, b.Handler(), paths[1])
	if !strings.HasPrefix(csp, "/*! @alpinejs/csp v"+alpine.Version) || !strings.Contains(csp, "MIT License") {
		t.Errorf("CSP build has no license banner: %.120s", csp)
	}
	std := alpine.New(alpine.Standard()).Paths()[2]
	if code, _, _ := get(t, b.Handler(), std); code != 404 {
		t.Errorf("standard build served without Standard(): %d", code)
	}
	if code, _, _ := get(t, b.Handler(), alpine.Prefix+"nope.js"); code != 404 {
		t.Errorf("unknown path: %d", code)
	}
}

func TestPathsAreStable(t *testing.T) {
	a, b := alpine.New(alpine.Standard()).Paths(), alpine.New(alpine.Standard()).Paths()
	if strings.Join(a, " ") != strings.Join(b, " ") || len(a) != 3 {
		t.Fatalf("%v != %v", a, b)
	}
}

func TestTags(t *testing.T) {
	b := alpine.New()
	paths := b.Paths()
	tags, err := b.Tags("", `n"1`)
	if err != nil {
		t.Fatal(err)
	}
	want := `<script defer src="` + paths[0] + `" nonce="n&#34;1"></script><script defer src="` + paths[1] + `" nonce="n&#34;1"></script>`
	if tags != want {
		t.Fatalf("got  %s\nwant %s", tags, want)
	}
	if tags, _ := b.Tags(alpine.ModeCSP, ""); strings.Contains(tags, "nonce") || strings.Count(tags, "<script defer") != 2 {
		t.Fatalf("no nonce: %s", tags)
	}
	if _, err := b.Tags(alpine.ModeStandard, ""); !errors.Is(err, alpine.ErrStandardDisabled) {
		t.Fatalf("standard without Standard(): %v", err)
	}
	if _, err := b.Tags("eval", ""); !errors.Is(err, alpine.ErrUnknownMode) {
		t.Fatalf("unknown mode: %v", err)
	}

	s := alpine.New(alpine.Standard())
	sp := s.Paths()
	if tags, _ := s.Tags("", ""); !strings.Contains(tags, sp[2]) || strings.Contains(tags, sp[1]) || strings.Index(tags, sp[0]) > strings.Index(tags, sp[2]) {
		t.Fatalf("standard default: %s", tags)
	}
	if tags, _ := s.Tags(alpine.ModeCSP, ""); !strings.Contains(tags, sp[1]) {
		t.Fatalf("csp on a standard bundle: %s", tags)
	}
}

// The plugin registers fletchPrecognition and, like the CSP build, never
// evaluates strings as code.
func TestPluginRegistersPrecognitionWithoutEval(t *testing.T) {
	b := alpine.New()
	_, _, src := get(t, b.Handler(), b.Paths()[0])
	for _, want := range []string{`Alpine.data("fletchPrecognition"`, `Precognition: "true"`, `"Precognition-Validate-Only"`} {
		if !strings.Contains(src, want) {
			t.Errorf("plugin has no %s", want)
		}
	}
	for _, bad := range []string{"eval(", "new Function", "Function(", "setTimeout(\"", "innerHTML"} {
		if strings.Contains(src, bad) {
			t.Errorf("plugin uses %s", bad)
		}
	}
}
