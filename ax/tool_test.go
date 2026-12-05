package ax

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestCanonicalTools(t *testing.T) {
	want := []string{"app_info", "routes", "components", "commands", "live_state", "schema", "query", "jobs", "logs", "last_error", "check", "state_plan", "docs_search", "ax_inspect"}
	reg := NewRegistry("0.1.0")
	var got []string
	for _, tool := range reg.Tools() {
		got = append(got, tool.Name)
		var schema struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(tool.Input, &schema); err != nil || schema.Type != "object" {
			t.Errorf("%s: input schema %s: %v", tool.Name, tool.Input, err)
		}
		if !tool.ReadOnly || tool.Summary == "" || (tool.Needs != Static && tool.Needs != Runtime) {
			t.Errorf("%s: %+v", tool.Name, tool)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	for _, name := range []string{"live_state", "query", "jobs", "logs", "last_error"} {
		if tool, _ := reg.Tool(name); tool.Needs != Runtime {
			t.Errorf("%s needs %s, want runtime", name, tool.Needs)
		}
	}
	if _, ok := reg.Tool("search-docs"); ok {
		t.Fatal("unknown tool found")
	}
}

func runMCP(t *testing.T, s *MCPServer, lines ...string) []map[string]json.RawMessage {
	t.Helper()
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var resps []map[string]json.RawMessage
	sc := bufio.NewScanner(&out)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("response is not JSON: %v\n%s", err, sc.Text())
		}
		resps = append(resps, m)
	}
	return resps
}

func testServer() *MCPServer {
	return &MCPServer{Name: "fletch", Version: "0.1.0", Tools: Tools(), Call: func(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, error) {
		switch tool {
		case "routes":
			return json.RawMessage(`[{"method":"GET","pattern":"/"}]`), nil
		case "logs":
			return nil, &ToolError{Code: "dev_not_running", Message: "no fletch dev server is running", Hint: "run fletch dev"}
		case "docs_search":
			return args, nil
		}
		return nil, errors.New("boom")
	}}
}

func TestMCPProtocol(t *testing.T) {
	resps := runMCP(t, testServer(),
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"routes","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"logs"}}`,
		`{"jsonrpc":"2.0","id":"five","method":"tools/call","params":{"name":"nope"}}`,
		`{"jsonrpc":"2.0","id":6,"method":"resources/list"}`,
		`not json`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"docs_search","arguments":{"query":"keyed list"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"app_info"}}`,
	)
	if len(resps) != 9 {
		t.Fatalf("want 9 responses (the notification gets none), got %d", len(resps))
	}
	expect := func(i int, field, want string) {
		t.Helper()
		var got, w any
		_ = json.Unmarshal(resps[i][field], &got)
		if err := json.Unmarshal([]byte(want), &w); err != nil {
			t.Fatal(err)
		}
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(w)
		if !bytes.Equal(gb, wb) {
			t.Errorf("response %d %s = %s, want %s", i, field, gb, wb)
		}
	}
	expect(0, "id", `1`)
	expect(0, "result", `{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"fletch","version":"0.1.0"}}`)
	expect(1, "result", `{}`)
	expect(2, "result", `{"content":[{"type":"text","text":"[{\"method\":\"GET\",\"pattern\":\"/\"}]"}]}`)
	expect(3, "result", `{"content":[{"type":"text","text":"{\"error\":{\"code\":\"dev_not_running\",\"message\":\"no fletch dev server is running\",\"hint\":\"run fletch dev\"}}"}],"isError":true}`)
	expect(4, "id", `"five"`)
	expect(4, "error", `{"code":-32602,"message":"unknown tool nope"}`)
	expect(5, "error", `{"code":-32601,"message":"method not found: resources/list"}`)
	expect(6, "id", `null`)
	expect(6, "error", `{"code":-32700,"message":"parse error"}`)
	expect(7, "result", `{"content":[{"type":"text","text":"{\"query\":\"keyed list\"}"}]}`)
	expect(8, "result", `{"content":[{"type":"text","text":"{\"error\":{\"code\":\"tool_failed\",\"message\":\"boom\"}}"}],"isError":true}`)
}

// TestMCPToolsListIsCompact holds tools/list to the 4k-token budget of the
// blueprint, measured as at most 14 KB of UTF-8 JSON.
func TestMCPToolsListIsCompact(t *testing.T) {
	resps := runMCP(t, testServer(), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	raw := resps[0]["result"]
	if len(raw) > 14<<10 {
		t.Fatalf("tools/list is %d bytes, over 14 KB", len(raw))
	}
	var list struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
			Annotations struct {
				ReadOnlyHint bool `json:"readOnlyHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != len(Tools()) {
		t.Fatalf("listed %d tools", len(list.Tools))
	}
	for _, tool := range list.Tools {
		if tool.Description == "" || len(tool.InputSchema) == 0 || !tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %+v", tool)
		}
	}
	if !strings.Contains(string(raw), `"live_state","description":"One Live session: fields (redacted), signals, seq, fingerprint (needs fletch dev)"`) {
		t.Errorf("runtime tools should say they need fletch dev:\n%s", raw)
	}
}

var testDocs = fstest.MapFS{
	"live-components.md":  {Data: []byte("# Live components\n\nIntro text about Live pages.\n\n## Keyed lists\n\nEvery `{for}` over a list needs a key so rows keep DOM identity.\n\n```go\n# not a heading\n```\n\n## Signals\n\nLocal and Shared signals hold client state.\n")},
	"routing-and-auth.md": {Data: []byte("# Routing and auth\n\n## Typed inputs\n\nEvery input implements Authorize or embeds fletch.Public.\n")},
	"notes.txt":           {Data: []byte("keyed keyed keyed")},
}

func TestDocIndexSearch(t *testing.T) {
	ix, err := BuildDocIndex(testDocs, "0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range ix.Sections {
		ids = append(ids, s.ID)
	}
	if !slices.Equal(ids, []string{"live-components", "live-components#keyed-lists", "live-components#signals", "routing-and-auth#typed-inputs"}) {
		t.Fatalf("sections = %v", ids)
	}
	hits := ix.Search("keyed list", 5)
	if len(hits) == 0 || hits[0].ID != "live-components#keyed-lists" || hits[0].Title != "Live components › Keyed lists" {
		t.Fatalf("hits = %+v", hits)
	}
	if !strings.Contains(hits[0].Snippet, "needs a key") {
		t.Errorf("snippet = %q", hits[0].Snippet)
	}
	if hits := ix.Search("authorize public", 1); len(hits) != 1 || hits[0].Path != "routing-and-auth.md" {
		t.Fatalf("hits = %+v", hits)
	}
	if hits := ix.Search("kubernetes", 5); len(hits) != 0 {
		t.Fatalf("unrelated query matched: %+v", hits)
	}

	b, err := json.Marshal(ix)
	if err != nil {
		t.Fatal(err)
	}
	back, err := LoadDocIndex(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := back.Search("keyed list", 5); len(got) != len(hits) && got[0].ID != "live-components#keyed-lists" {
		t.Fatalf("reloaded index: %+v", got)
	}
}

func sampleReport() *InspectReport {
	return &InspectReport{
		Fletch:     "0.1.0-dev",
		Subsystems: map[string]SubsystemInfo{"storage": {Provider: "storage.disk"}, "cache": {Provider: "cache.memory"}},
		Images: &ImagesInspect{Presets: []PresetInspect{
			{Name: "avatar", Widths: []int{48, 96}},
			{Name: "hero", Widths: []int{640, 1280}},
		}},
		Elements: []ElementInspect{
			{Tag: "f:icon", Mode: "static_only", Attrs: []AttrInspect{{Name: "name", Type: "string", Required: true}}},
			{Tag: "f:img", Mode: "static_or_runtime", Attrs: []AttrInspect{{Name: "preset", Type: "enum"}}},
		},
	}
}

func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		files[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestSyncWritesEveryFile(t *testing.T) {
	for _, rep := range []*InspectReport{nil, sampleReport()} {
		dir := t.TempDir()
		res, err := Sync(dir, SyncInput{Version: "0.1.0-dev", Module: "example.com/app", Report: rep, Docs: testDocs, Skills: testSkills})
		if err != nil {
			t.Fatal(err)
		}
		files := readTree(t, dir)
		for _, name := range append([]string{"AGENTS.md", ".mcp.json", DocsIndexFile}, skillPaths()...) {
			if _, ok := files[name]; !ok {
				t.Errorf("missing %s (wrote %v)", name, res.Wrote)
			}
		}
		if _, ok := files["CLAUDE.md"]; ok {
			t.Errorf("Sync wrote CLAUDE.md")
		}
		if !strings.HasPrefix(files["AGENTS.md"], "<!-- fletch:begin v0.1.0 -->\n") || !strings.HasSuffix(files["AGENTS.md"], "<!-- fletch:end -->\n") {
			t.Errorf("AGENTS.md markers:\n%s", files["AGENTS.md"])
		}
		for _, tool := range Tools() {
			row := "| `fletch inspect " + tool.Name + " --json` | " + tool.Name + ` (MCP server "fletch") |`
			if !strings.Contains(files["AGENTS.md"], row) {
				t.Errorf("AGENTS.md has no row %q", row)
			}
		}
		var mcp struct {
			MCPServers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(files[".mcp.json"]), &mcp); err != nil || mcp.MCPServers["fletch"].Command != "fletch" || !slices.Equal(mcp.MCPServers["fletch"].Args, []string{"mcp"}) {
			t.Errorf(".mcp.json = %s (%v)", files[".mcp.json"], err)
		}
		ix, err := LoadDocIndex([]byte(files[DocsIndexFile]))
		if err != nil || len(ix.Search("signals", 1)) != 1 {
			t.Errorf("docs index: %v", err)
		}
		plugins := files[".agents/skills/crest-plugins/SKILL.md"]
		if !strings.HasPrefix(plugins, "---\nname: crest-plugins\ndescription: \"Use when") {
			t.Errorf("skill frontmatter:\n%s", plugins)
		}
		if rep != nil && (!strings.Contains(plugins, "- `<f:img>` (static_or_runtime): preset enum") ||
			!strings.Contains(files[".agents/skills/images-and-uploads/SKILL.md"], "- preset `hero`: widths 640, 1280")) {
			t.Errorf("skills do not list the inspected elements and presets:\n%s", plugins)
		}
	}
}

func skillPaths() []string {
	var out []string
	for _, topic := range []string{"live-components", "modules", "data-and-migrations", "routes-and-auth", "jobs-and-schedule", "testing", "config-and-credentials", "storage", "pubsub-and-events", "alpine-and-assets", "images-and-uploads", "crest-plugins", "multi-node", "admin-dashboards", "hosting-and-domains"} {
		out = append(out, ".agents/skills/"+topic+"/SKILL.md")
	}
	return out
}

func TestSyncPreservesUserText(t *testing.T) {
	dir := t.TempDir()
	user := "# My app\n\r\nHand-written notes \xe2\x9c\x93 with  odd   spacing\n"
	tail := "\n## After\n\ttabbed text, no trailing newline"
	stale := "<!-- fletch:begin v0.0.9 -->\nold generated text\n<!-- fletch:end -->\n"
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(user+stale+tail), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("my own claude notes\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte(`{"mcpServers":{"other":{"command":"x"}},"extra":1}`), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}

	in := SyncInput{Version: "0.1.0"}
	if _, err := Sync(dir, in); err != nil {
		t.Fatal(err)
	}
	files := readTree(t, dir)
	want := user + RenderAgentsBlock(in) + tail
	if files["AGENTS.md"] != want {
		t.Fatalf("AGENTS.md:\n%q\nwant:\n%q", files["AGENTS.md"], want)
	}
	if files["CLAUDE.md"] != "my own claude notes\n" {
		t.Fatalf("CLAUDE.md overwritten: %q", files["CLAUDE.md"])
	}
	var mcp map[string]any
	if err := json.Unmarshal([]byte(files[".mcp.json"]), &mcp); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	servers := mcp["mcpServers"].(map[string]any)
	if servers["other"] == nil || servers["fletch"] == nil || mcp["extra"] != float64(1) {
		t.Fatalf(".mcp.json lost keys: %s", files[".mcp.json"])
	}
	if _, err := Sync(dir, in); err != nil {
		t.Fatal(err)
	}
	if again := readTree(t, dir)["AGENTS.md"]; again != want {
		t.Fatalf("second sync changed AGENTS.md:\n%q", again)
	}
}

func TestMergeAgents(t *testing.T) {
	block := "<!-- fletch:begin v0.1.0 -->\nX\n<!-- fletch:end -->\n"
	cases := []struct{ in, want string }{
		{"", block},
		{"user", "user\n\n" + block},
		{"user\n", "user\n\n" + block},
	}
	for _, c := range cases {
		got, err := MergeAgents([]byte(c.in), block)
		if err != nil || string(got) != c.want {
			t.Errorf("MergeAgents(%q) = %q, %v", c.in, got, err)
		}
	}
	for _, bad := range []string{"a\n<!-- fletch:begin v0.1.0 -->\nno end", "only <!-- fletch:end -->"} {
		if _, err := MergeAgents([]byte(bad), block); err == nil {
			t.Errorf("MergeAgents(%q): want an error", bad)
		}
	}
}

// TestDriftGeneratedFiles is the #844 drift test: every tool, element, and
// preset that a generated AGENTS.md or SKILL.md names is one the registry
// and the inspect report have, and the AGENTS.md block fits its budget.
func TestDriftGeneratedFiles(t *testing.T) {
	for _, rep := range []*InspectReport{nil, sampleReport()} {
		dir := t.TempDir()
		if _, err := Sync(dir, SyncInput{Version: "0.1.0-dev", Module: "example.com/app", Report: rep, Skills: testSkills}); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		refs := 0
		for name, text := range readTree(t, dir) {
			if strings.HasSuffix(name, ".md") {
				files[name] = text
				refs += len(ToolRefs(text))
			}
		}
		if len(files) != len(skillPaths())+1 || refs < len(Tools()) {
			t.Fatalf("checked %d files with %d tool references", len(files), refs)
		}
		for _, err := range CheckDrift(files, rep) {
			t.Error(err)
		}
		block, _ := AgentsBlock([]byte(files["AGENTS.md"]))
		if n := strings.Count(block, "\n") + 1; n > MaxAgentsLines {
			t.Errorf("AGENTS.md block is %d lines", n)
		}
	}
}

func TestDriftCatchesBadReferences(t *testing.T) {
	long := "<!-- fletch:begin v0.1.0 -->\n" + strings.Repeat("x\n", MaxAgentsLines) + "<!-- fletch:end -->\n"
	files := map[string]string{
		"AGENTS.md": "<!-- fletch:begin v0.1.0 -->\nRun `fletch inspect search-docs --json`.\n<!-- fletch:end -->\nUser text may say fletch inspect anything.\n",
		".agents/skills/x/SKILL.md": "- `fletch inspect routes --json`, or route_list (MCP server \"fletch\")\n" +
			"Call mcp__fletch__docs_search or mcp__fletch__search_docs.\n- `<f:video>` (static_only): none\n- preset `banner`: widths 1\n",
		"big/AGENTS.md": long,
	}
	var msgs []string
	for _, err := range CheckDrift(files, sampleReport()) {
		msgs = append(msgs, err.Error())
	}
	want := []string{
		`.agents/skills/x/SKILL.md: names tool "route_list", which the registry does not have`,
		`.agents/skills/x/SKILL.md: names tool "search_docs", which the registry does not have`,
		`.agents/skills/x/SKILL.md: lists element <f:video>, which ax_inspect does not report`,
		`.agents/skills/x/SKILL.md: lists preset "banner", which ax_inspect does not report`,
		`AGENTS.md: names tool "search-docs", which the registry does not have`,
		"big/AGENTS.md: generated block is 152 lines, over 150",
	}
	slices.Sort(msgs)
	slices.Sort(want)
	if !slices.Equal(msgs, want) {
		t.Fatalf("drift errors:\n%s\nwant:\n%s", strings.Join(msgs, "\n"), strings.Join(want, "\n"))
	}
}

func TestMCPRejectsNonRequestsAndBadIDs(t *testing.T) {
	resps := runMCP(t, testServer(),
		`{"jsonrpc":"2.0","id":1,"method":`,
		`42`,
		`"str"`,
		`[]`,
		`null`,
		`{"jsonrpc":"2.0","id":{},"method":"ping"}`,
		`{"jsonrpc":"2.0","id":[1],"method":"ping"}`,
		`{"jsonrpc":"2.0","id":true,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":"a","method":"ping"}`,
		`{"jsonrpc":"2.0","id":-1.5,"method":"ping"}`,
	)
	want := []int{-32700, -32600, -32600, -32600, -32600, -32600, -32600, -32600, 0, 0, 0}
	if len(resps) != len(want) {
		t.Fatalf("got %d responses, want %d", len(resps), len(want))
	}
	for i, code := range want {
		var e struct {
			Code int `json:"code"`
		}
		if raw, ok := resps[i]["error"]; ok {
			if err := json.Unmarshal(raw, &e); err != nil {
				t.Fatalf("response %d: decode error: %v", i, err)
			}
		}
		if e.Code != code {
			t.Errorf("response %d: error code %d, want %d (%s)", i, e.Code, code, resps[i]["error"])
		}
		if code != 0 && string(resps[i]["id"]) != "null" {
			t.Errorf("response %d: id %s, want null", i, resps[i]["id"])
		}
	}
	if string(resps[9]["id"]) != `"a"` || string(resps[10]["id"]) != `-1.5` {
		t.Errorf("valid ids not echoed: %s %s", resps[9]["id"], resps[10]["id"])
	}
}

func TestMergeAgentsKeepsCRLFAfterTheBlock(t *testing.T) {
	block := "<!-- fletch:begin v0.1.0 -->\nNEW\n<!-- fletch:end -->\n"
	in := "Top\r\n\r\n<!-- fletch:begin v0.0.9 -->\r\nOLD\r\n<!-- fletch:end -->\r\nAfter\r\n"
	got, err := MergeAgents([]byte(in), block)
	want := "Top\r\n\r\n<!-- fletch:begin v0.1.0 -->\nNEW\n<!-- fletch:end -->\r\nAfter\r\n"
	if err != nil || string(got) != want {
		t.Fatalf("MergeAgents = %q, %v\nwant %q", got, err, want)
	}
	again, err := MergeAgents(got, block)
	if err != nil || string(again) != want {
		t.Fatalf("second merge = %q, %v", again, err)
	}
}

func TestDriftCatchesUnknownElementAttrs(t *testing.T) {
	files := map[string]string{
		".agents/skills/crest-plugins/SKILL.md": "- `<f:icon>` (static_only): name string (required), size int\n" +
			"- `<f:img>` (static_or_runtime): preset enum\n",
	}
	var msgs []string
	for _, err := range CheckDrift(files, sampleReport()) {
		msgs = append(msgs, err.Error())
	}
	want := []string{".agents/skills/crest-plugins/SKILL.md: lists attribute size of <f:icon>, which ax_inspect does not report"}
	if !slices.Equal(msgs, want) {
		t.Fatalf("drift errors: %q", msgs)
	}
}

func TestElementInspectKeepsVersionAndPrefix(t *testing.T) {
	r := NewRegistry("0.1.0")
	r.AddElement(ElementInspect{Tag: "x:", Prefix: true, Version: "2", Source: "s", Mode: "static_only", Attrs: []AttrInspect{}})
	b, err := r.InspectJSON()
	if err != nil {
		t.Fatal(err)
	}
	var rep InspectReport
	if err := json.Unmarshal(b, &rep); err != nil || len(rep.Elements) != 1 || !rep.Elements[0].Prefix || rep.Elements[0].Version != "2" {
		t.Fatalf("round trip: %+v %v", rep.Elements, err)
	}
}
