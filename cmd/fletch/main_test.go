package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestAxInspectJSON(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"ax", "inspect", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var rep struct {
		Fletch     string `json:"fletch"`
		Subsystems map[string]struct {
			Provider string `json:"provider"`
		} `json:"subsystems"`
		Assets *struct {
			Manifest *struct {
				Entries int `json:"entries"`
			} `json:"manifest"`
		} `json:"assets"`
		Images *struct {
			Formats   []string `json:"formats"`
			MaxPixels int      `json:"max_pixels"`
		} `json:"images"`
		Elements []struct {
			Tag    string `json:"tag"`
			Source string `json:"source"`
			Mode   string `json:"mode"`
			Attrs  []struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"attrs"`
		} `json:"elements"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if rep.Fletch == "" || rep.Assets == nil || rep.Assets.Manifest == nil || rep.Images == nil || rep.Images.MaxPixels == 0 {
		t.Fatalf("missing sections:\n%s", out.String())
	}
	want := map[string]string{
		"assets": "assets.default", "images": "images.local", "storage": "storage.disk",
		"cache": "cache.memory", "quiver": "quiver.memory", "sessions": "auth.memorysessions",
		"auth": "auth.none", "pubsub": "pubsub.memory", "mailer": "mail.outbox",
	}
	if len(rep.Subsystems) != len(want) {
		t.Errorf("subsystems = %+v", rep.Subsystems)
	}
	for name, provider := range want {
		if rep.Subsystems[name].Provider != provider {
			t.Errorf("subsystem %s = %q, want %q", name, rep.Subsystems[name].Provider, provider)
		}
	}
	if len(rep.Elements) != 1 {
		t.Fatalf("elements = %+v", rep.Elements)
	}
	e := rep.Elements[0]
	if e.Tag != "f:icon" || e.Source != "github.com/fletchhq/fletch/elements/icon" || e.Mode != "static_only" ||
		len(e.Attrs) != 3 || e.Attrs[0].Name != "name" || e.Attrs[2].Type != "int" {
		t.Errorf("element = %+v", e)
	}
}

func TestInspectRoutesJSON(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"inspect", "routes", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var routes []struct {
		Method  string `json:"method"`
		Pattern string `json:"pattern"`
	}
	if err := json.Unmarshal(out.Bytes(), &routes); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	var assets, runtime bool
	for _, r := range routes {
		assets = assets || r.Method == "ANY" && r.Pattern == "/assets/"
		runtime = runtime || r.Method == "GET" && strings.HasPrefix(r.Pattern, "/_fletch/runtime.")
	}
	if !assets || !runtime {
		t.Fatalf("routes = %s", out.String())
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"ax"}, {"ax", "nope"}, {"ax", "inspect", "extra"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "usage:") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errOut.String())
		}
	}
}
