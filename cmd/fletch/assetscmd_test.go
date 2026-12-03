package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/assets"
)

var fingerprintedRE = regexp.MustCompile(`^app\.[0-9a-f]{8}\.(css|js)$`)

func TestAssetsBuildFingerprintsResources(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"resources/css/app.css":   "body { color: red; }\n",
		"resources/js/app.js":     "document.title = 'x'\n",
		"resources/img/pixel.svg": "<svg xmlns=\"http://www.w3.org/2000/svg\"/>\n",
		"assets/ignored.css":      "a{}\n",
	})
	out, errOut, code := runCLI(t, "assets", "build")
	if code != 0 || !strings.Contains(out, "built 3 assets from resources into public/dist") {
		t.Fatalf("exit %d %q %s", code, out, errOut)
	}
	b, err := os.ReadFile("public/dist/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m assets.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, logical := range []string{"css/app.css", "js/app.js", "img/pixel.svg"} {
		a, ok := m.Entries[logical]
		if !ok {
			t.Errorf("manifest lacks %s: %v", logical, m.Entries)
			continue
		}
		file := filepath.Join("public", "dist", filepath.FromSlash(strings.TrimPrefix(a.URL, "/assets/")))
		if _, err := os.Stat(file); err != nil {
			t.Errorf("%s: no built file %s", logical, file)
		}
		if a.Integrity == "" {
			t.Errorf("%s has no integrity", logical)
		}
	}
	if !fingerprintedRE.MatchString(filepath.Base(m.Entries["css/app.css"].URL)) || !fingerprintedRE.MatchString(filepath.Base(m.Entries["js/app.js"].URL)) {
		t.Errorf("urls are not fingerprinted: %v", m.Entries)
	}
	if _, ok := m.Entries["ignored.css"]; ok {
		t.Error("assets/ was read although resources/ exists")
	}

	old := m.Entries["css/app.css"].URL
	writeFiles(t, map[string]string{"resources/css/app.css": "body { color: blue; }\n"})
	if _, errOut, code := runCLI(t, "assets", "build"); code != 0 {
		t.Fatal(errOut)
	}
	b, _ = os.ReadFile("public/dist/manifest.json")
	json.Unmarshal(b, &m)
	if m.Entries["css/app.css"].URL == old {
		t.Error("the fingerprint did not change with the content")
	}
	if _, err := os.Stat(filepath.Join("public", "dist", filepath.FromSlash(strings.TrimPrefix(old, "/assets/")))); err == nil {
		t.Error("the previous build's file was left behind")
	}
}

func TestAssetsBuildFlagsAndRefusals(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, errOut, code := runCLI(t, "assets", "build"); code != 1 || !strings.Contains(errOut, "no resources/ or assets/") {
		t.Fatalf("no sources: exit %d %s", code, errOut)
	}
	if _, _, code := runCLI(t, "assets"); code != 2 {
		t.Fatalf("assets alone: exit %d", code)
	}
	writeFiles(t, map[string]string{"assets/css/site.css": "a{}\n"})
	out, errOut, code := runCLI(t, "assets", "build", "--out", "dist", "--json")
	if code != 0 {
		t.Fatalf("legacy assets/: exit %d %s", code, errOut)
	}
	var m assets.Manifest
	if err := json.Unmarshal([]byte(out), &m); err != nil || m.Entries["css/site.css"].URL == "" || !fileExists("dist/manifest.json") {
		t.Fatalf("--json: %v\n%s", err, out)
	}
}
