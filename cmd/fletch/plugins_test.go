package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const imgPluginsGo = `//go:build fletchbuild

package main

import (
	"github.com/fletchhq/fletch/cmd/fletchbuild"
	"github.com/fletchhq/fletch/elements/img"
	"github.com/fletchhq/fletch/images"
)

func main() {
	fletchbuild.Main(fletchbuild.Elements(img.Element(img.Presets(images.Preset{
		Name: "logo", Widths: []int{16}, Fit: images.Within, Formats: []images.Format{images.PNG},
	}))))
}
`

func writeFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestPluginArtifactsGoToAssetsGen: fletch gen writes plugin artifacts to
// assets/gen, and check --cold-plugins compares against the same place.
func TestPluginArtifactsGoToAssetsGen(t *testing.T) {
	dir := genApp(t, false)
	m := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for i := range m.Pix {
		m.Pix[i] = uint8(i)
	}
	m.Set(0, 0, color.White)
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, m); err != nil {
		t.Fatal(err)
	}
	writeFile(t, "assets/img/logo.png", pngData.Bytes())
	writeFile(t, pluginsFile, []byte(imgPluginsGo))
	writeFile(t, "views/page.crest", []byte(`<p><f:img src="img/logo.png" preset="logo" sizes="16px" alt="Logo" /></p>`+"\n"))

	genOK(t, "./views")
	gen, err := filepath.Glob(filepath.Join(dir, "assets", "gen", "logo-16.*.png"))
	if err != nil || len(gen) != 1 {
		t.Fatalf("artifacts in assets/gen: %v %v", gen, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".crest", "assets")); err == nil {
		t.Fatal("artifacts also went to .crest/assets")
	}

	var out, errOut bytes.Buffer
	if code := run([]string{"check", "--json", "--cold-plugins", "--go=false"}, &out, &errOut); code != 0 || strings.Contains(out.String(), "W0343") {
		t.Fatalf("check --cold-plugins with committed artifacts: exit %d\n%s%s", code, out.String(), errOut.String())
	}
	os.Remove(gen[0])
	out.Reset()
	run([]string{"check", "--json", "--cold-plugins", "--go=false"}, &out, &errOut)
	if !strings.Contains(out.String(), "W0343") || !strings.Contains(out.String(), "assets/gen") {
		t.Fatalf("check --cold-plugins did not look in assets/gen:\n%s", out.String())
	}
}

// TestAxInspectKeepsPluginSpecVersion reads element specs from the
// compiler's describe --json and keeps their version.
func TestAxInspectKeepsPluginSpecVersion(t *testing.T) {
	genApp(t, true)
	var out, errOut bytes.Buffer
	if code := run([]string{"ax", "inspect", "elements", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var els []struct {
		Tag     string `json:"tag"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(out.Bytes(), &els); err != nil || len(els) != 1 || els[0].Tag != "f:icon" || els[0].Version != "1" {
		t.Fatalf("elements: %v\n%s", err, out.String())
	}
}
