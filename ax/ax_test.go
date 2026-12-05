package ax

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func sameJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("got is not JSON: %v\n%s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want is not JSON: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("JSON differs\n got: %s\nwant: %s", got, want)
	}
}

func TestDiagnosticJSON(t *testing.T) {
	d := Diagnostic{
		Code:     "W0105",
		Severity: SeverityError,
		File:     "app/routes.go",
		Line:     14,
		Col:      2,
		Message:  `route GET /api/v1/boards/{id}/tasks binds path param "id" but api.ListTasks has no field tagged path:"id"`,
		Fix: &Fix{
			Kind:   FixEdit,
			File:   "app/api/tasks.go",
			Line:   12,
			Insert: "\tBoardID int64 `path:\"id\"`\n",
		},
		Doc: "fletch docs show routing/params",
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, b, `{
  "code": "W0105",
  "severity": "error",
  "file": "app/routes.go",
  "line": 14,
  "col": 2,
  "message": "route GET /api/v1/boards/{id}/tasks binds path param \"id\" but api.ListTasks has no field tagged path:\"id\"",
  "fix": {"kind": "edit", "file": "app/api/tasks.go", "line": 12, "insert": "\tBoardID int64 `+"`path:\\\"id\\\"`"+`\n"},
  "doc": "fletch docs show routing/params"
}`)

	var back Diagnostic
	if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, d) {
		t.Fatalf("round trip: %+v, %v", back, err)
	}
}

func TestDiagnosticFixKinds(t *testing.T) {
	cmd, _ := json.Marshal(Diagnostic{Code: "W0001", Severity: SeverityWarning, Message: "stale", Fix: &Fix{Kind: FixCommand, Command: "fletch gen"}})
	sameJSON(t, cmd, `{"code":"W0001","severity":"warning","file":"","line":0,"col":0,"message":"stale","fix":{"kind":"command","command":"fletch gen"}}`)

	none, _ := json.Marshal(Diagnostic{Code: "GO", Severity: SeverityInfo, Message: "m", Fix: &Fix{Kind: FixNone}})
	if !strings.Contains(string(none), `"fix":{"kind":"none"}`) {
		t.Fatalf("none fix = %s", none)
	}

	bare, _ := json.Marshal(Diagnostic{Code: "X", Severity: SeverityError, Message: "m"})
	if strings.Contains(string(bare), `"fix"`) || strings.Contains(string(bare), `"doc"`) {
		t.Fatalf("nil fix and empty doc must be omitted: %s", bare)
	}
}

func sampleRegistry() *Registry {
	r := NewRegistry("0.1.0")
	r.SetSubsystem("assets", SubsystemInfo{Provider: "assets.default"})
	r.SetSubsystem("images", SubsystemInfo{Provider: "images.local", Processor: "images.purego@0.1.0", Store: "disk:data/variants"})
	r.SetSubsystem("cache", SubsystemInfo{Provider: "cache.memory", Settings: map[string]string{"max_bytes": "64MiB"}})
	r.SetAssets(AssetsInspect{
		Transformers: []string{"tailwind@4.3.5", "esbuild", "copy"},
		Precompress:  []string{"br", "gz"},
		SRI:          "sha384",
		Manifest:     ManifestInspect{Entries: 41, Built: "2026-12-01T19:02:11Z"},
	})
	r.SetImages(ImagesInspect{
		Formats:          []string{"webp", "jpeg", "png"},
		Sources:          []string{"static", "storage"},
		SignedTransforms: true,
		MaxPixels:        40000000,
		Presets: []PresetInspect{
			{Name: "avatar", Widths: []int{48, 96, 192}, Aspect: "1:1", Fit: "cover", Formats: []string{"webp", "jpeg"}, Placeholder: "none"},
			{Name: "hero", Widths: []int{640, 960, 1280, 1920, 2560}, Fit: "within", Formats: []string{"webp", "jpeg"}, Placeholder: "blur"},
		},
	})
	r.AddElement(ElementInspect{
		Tag: "f:img", Source: "github.com/fletchhq/fletch/elements/img", Mode: "static_or_runtime",
		Description: "Responsive image from a repo asset or an upload, through an image preset.",
		Attrs: []AttrInspect{
			{Name: "src", Type: "images.Ref", Required: true, Doc: "A string literal is a repo asset path"},
			{Name: "preset", Type: "enum", Enum: []string{"avatar", "hero"}, Required: true},
			{Name: "priority", Type: "bool", Default: "false"},
		},
	})
	return r
}

func TestInspectReportJSON(t *testing.T) {
	b, err := sampleRegistry().InspectJSON()
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, b, `{
 "fletch":"0.1.0",
 "subsystems":{
  "assets":{"provider":"assets.default"},
  "images":{"provider":"images.local","processor":"images.purego@0.1.0","store":"disk:data/variants"},
  "cache":{"provider":"cache.memory","settings":{"max_bytes":"64MiB"}}},
 "assets":{"transformers":["tailwind@4.3.5","esbuild","copy"],"cdn":"","precompress":["br","gz"],"sri":"sha384",
  "manifest":{"entries":41,"built":"2026-12-01T19:02:11Z"}},
 "images":{"formats":["webp","jpeg","png"],"sources":["static","storage"],"signed_transforms":true,"max_pixels":40000000,
  "presets":[
   {"name":"avatar","widths":[48,96,192],"aspect":"1:1","fit":"cover","formats":["webp","jpeg"],"placeholder":"none"},
   {"name":"hero","widths":[640,960,1280,1920,2560],"fit":"within","formats":["webp","jpeg"],"placeholder":"blur"}]},
 "elements":[
  {"tag":"f:img","source":"github.com/fletchhq/fletch/elements/img","mode":"static_or_runtime","raw_body":false,
   "description":"Responsive image from a repo asset or an upload, through an image preset.",
   "attrs":[{"name":"src","type":"images.Ref","required":true,"doc":"A string literal is a repo asset path"},
            {"name":"preset","type":"enum","enum":["avatar","hero"],"required":true},
            {"name":"priority","type":"bool","default":"false"}]}]}`)
}

func TestEmptyReportHasStableShape(t *testing.T) {
	b, err := NewRegistry("0.0.0").InspectJSON()
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, b, `{"fletch":"0.0.0","subsystems":{},"elements":[]}`)
}

func TestDeterministicOutput(t *testing.T) {
	routes := []RouteInfo{
		{Method: "POST", Pattern: "/tasks", InputType: "api.Create"},
		{Method: "GET", Pattern: "/tasks", Name: "tasks"},
		{Method: "GET", Pattern: "/boards/{id}", Name: "board"},
	}
	comps := []ComponentInfo{{Name: "TaskBoard", Package: "pages"}, {Name: "Card", Package: "components", Kind: "static"}}

	build := func(order []int) []byte {
		r := NewRegistry("0.1.0")
		for _, i := range order {
			r.AddRoute(routes[i])
		}
		for _, i := range order {
			r.AddComponent(comps[i%len(comps)])
		}
		b, err := r.RoutesJSON()
		if err != nil {
			t.Fatal(err)
		}
		c, err := r.ComponentsJSON()
		if err != nil {
			t.Fatal(err)
		}
		return append(b, c...)
	}
	a, b := build([]int{0, 1, 2}), build([]int{2, 1, 0})
	if string(a) != string(b) {
		t.Fatalf("order changed output:\n%s\n---\n%s", a, b)
	}
	if !strings.HasSuffix(string(a), "\n") {
		t.Fatal("output must end with a newline")
	}
	full, _ := sampleRegistry().InspectJSON()
	again, _ := sampleRegistry().InspectJSON()
	if string(full) != string(again) {
		t.Fatal("two identical registries must render identical bytes")
	}
}

func TestRegistryQueries(t *testing.T) {
	r := NewRegistry("0.1.0")
	r.AddRoute(RouteInfo{Method: "GET", Pattern: "/b", Name: "bee"})
	r.AddRoute(RouteInfo{Method: "POST", Pattern: "/a"})
	r.AddRoute(RouteInfo{Method: "GET", Pattern: "/a"})
	r.AddRoute(RouteInfo{Method: "GET", Pattern: "/b", Name: "bee", OutputType: "replaced"})

	var order []string
	for _, ri := range r.Routes() {
		order = append(order, ri.Method+" "+ri.Pattern)
	}
	if want := []string{"GET /a", "POST /a", "GET /b"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("Routes order = %v, want %v", order, want)
	}
	if ri, ok := r.Route("GET", "/b"); !ok || ri.OutputType != "replaced" {
		t.Fatalf("Route = %+v, %v (re-adding must replace)", ri, ok)
	}
	if _, ok := r.Route("DELETE", "/b"); ok {
		t.Fatal("unexpected route")
	}
	if ri, ok := r.RouteByName("bee"); !ok || ri.Pattern != "/b" {
		t.Fatalf("RouteByName = %+v, %v", ri, ok)
	}
	if _, ok := r.RouteByName(""); ok {
		t.Fatal("empty name must not match unnamed routes")
	}

	r.AddComponent(ComponentInfo{Name: "Zed", Package: "p"})
	r.AddComponent(ComponentInfo{Name: "Alpha", Package: "p"})
	if cs := r.Components(); len(cs) != 2 || cs[0].Name != "Alpha" {
		t.Fatalf("Components = %+v", cs)
	}
	if c, ok := r.Component("Zed"); !ok || c.Package != "p" {
		t.Fatalf("Component = %+v, %v", c, ok)
	}
	if _, ok := r.Component("none"); ok {
		t.Fatal("unexpected component")
	}

	s := sampleRegistry()
	if sub, ok := s.Subsystem("cache"); !ok || sub.Settings["max_bytes"] != "64MiB" {
		t.Fatalf("Subsystem = %+v, %v", sub, ok)
	}
	if _, ok := s.Subsystem("nope"); ok {
		t.Fatal("unexpected subsystem")
	}
	if e, ok := s.Element("f:img"); !ok || len(e.Attrs) != 3 {
		t.Fatalf("Element = %+v, %v", e, ok)
	}
	if _, ok := s.Element("nope"); ok {
		t.Fatal("unexpected element")
	}
	s.AddElement(ElementInspect{Tag: "CodeShot", Source: "x", Mode: "static_only"})
	if els := s.Elements(); len(els) != 2 || els[0].Tag != "CodeShot" || els[0].Attrs == nil {
		t.Fatalf("Elements = %+v", els)
	}
}

func TestRegistryCopiesInput(t *testing.T) {
	r := NewRegistry("0.1.0")
	settings := map[string]string{"k": "v"}
	r.SetSubsystem("cache", SubsystemInfo{Provider: "p", Settings: settings})
	settings["k"] = "changed"
	enum := []string{"a"}
	r.AddElement(ElementInspect{Tag: "t", Attrs: []AttrInspect{{Name: "x", Enum: enum}}})
	enum[0] = "changed"

	if sub, _ := r.Subsystem("cache"); sub.Settings["k"] != "v" {
		t.Fatal("registry must copy subsystem settings")
	}
	if e, _ := r.Element("t"); e.Attrs[0].Enum[0] != "a" {
		t.Fatal("registry must copy element attrs")
	}
	rep := r.Report()
	rep.Subsystems["cache"].Settings["k"] = "mutated"
	if sub, _ := r.Subsystem("cache"); sub.Settings["k"] != "v" {
		t.Fatal("Report must not alias registry state")
	}
}

func TestRegistryConcurrentUse(t *testing.T) {
	r := NewRegistry("0.1.0")
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				r.AddRoute(RouteInfo{Method: "GET", Pattern: fmt.Sprintf("/r/%d/%d", g, i)})
				r.AddComponent(ComponentInfo{Name: fmt.Sprintf("C%d_%d", g, i)})
				r.SetSubsystem(fmt.Sprintf("s%d", g), SubsystemInfo{Provider: "p"})
				if _, err := r.InspectJSON(); err != nil {
					t.Error(err)
					return
				}
				r.Routes()
			}
		}()
	}
	wg.Wait()
	if n := len(r.Routes()); n != 800 {
		t.Fatalf("routes = %d, want 800", n)
	}
}

func TestRegistryKeepsSameRouteOnDifferentHosts(t *testing.T) {
	r := NewRegistry("test")
	r.AddRoute(RouteInfo{Method: "GET", Pattern: "/", Host: "b.example.com"})
	r.AddRoute(RouteInfo{Method: "GET", Pattern: "/", Host: "a.example.com"})
	r.AddRoute(RouteInfo{Method: "GET", Pattern: "/"})
	routes := r.Routes()
	if len(routes) != 3 || routes[0].Host != "" || routes[1].Host != "a.example.com" || routes[2].Host != "b.example.com" {
		t.Fatalf("routes = %+v", routes)
	}
	if info, ok := r.Route("GET", "/"); !ok || info.Host != "" {
		t.Fatalf("Route = %+v %v", info, ok)
	}
	b, err := json.Marshal(RouteInfo{Method: "GET", Pattern: "/"})
	if err != nil || strings.Contains(string(b), "host") {
		t.Fatalf("host-agnostic route JSON = %s", b)
	}
}
