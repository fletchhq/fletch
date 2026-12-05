package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/aikit/mcp"
	"github.com/fletchhq/aikit/mcp/mcptest"
	"github.com/fletchhq/fletch/ax"
)

func stubCall(_ context.Context, tool string, args json.RawMessage) (json.RawMessage, error) {
	switch tool {
	case "routes":
		return json.RawMessage(`[{"method":"GET","pattern":"/"}]`), nil
	case "logs":
		return nil, &ax.ToolError{Code: "dev_not_running", Message: "no fletch dev server is running", Hint: "run fletch dev"}
	case "docs_search":
		return args, nil
	}
	return nil, errors.New("boom")
}

var mcpTestDocs = fstest.MapFS{
	"live-components.md": {Data: []byte("# Live components\n\nKeyed lists need a key.\n")},
	"guides/deploy.md":   {Data: []byte("# Deploying\n\nOne binary.\n")},
	"notes.txt":          {Data: []byte("not a doc")},
}

var mcpTestSkills = fstest.MapFS{
	"fletch/topics/live-components/SKILL.md": {Data: []byte("---\nname: live-components\ndescription: Use when building Live pages.\n---\n\n# Live\n\nKey every list.\n")},
}

func testMCPServer(t *testing.T, docs, skills fs.FS) *mcp.Server {
	t.Helper()
	srv, err := newMCPServer("0.1.0", ax.Tools(), stubCall, docs, skills, nil)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// serveTestMCP is the stdio server the inspector test runs as a process.
func serveTestMCP() int {
	srv, err := newMCPServer("0.1.0", ax.Tools(), stubCall, mcpTestDocs, mcpTestSkills, nil)
	if err != nil {
		return 1
	}
	if err := srv.ServeStdio(context.Background(), os.Stdin, os.Stdout); err != nil {
		return 1
	}
	return 0
}

func runMCP(t *testing.T, s *mcp.Server, lines ...string) []map[string]json.RawMessage {
	t.Helper()
	var out bytes.Buffer
	if err := s.ServeStdio(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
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

// TestMCPProtocol is the protocol test of the former ax.MCPServer, run
// against the ai/mcp binding of `fletch mcp` without docs or skills.
func TestMCPProtocol(t *testing.T) {
	resps := runMCP(t, testMCPServer(t, nil, nil),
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
	resps := runMCP(t, testMCPServer(t, nil, nil), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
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
				ReadOnlyHint    bool  `json:"readOnlyHint"`
				DestructiveHint *bool `json:"destructiveHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != len(ax.Tools()) {
		t.Fatalf("listed %d tools", len(list.Tools))
	}
	for _, tool := range list.Tools {
		canonical, _ := ax.LookupTool(tool.Name)
		if tool.Description == "" || len(tool.InputSchema) == 0 || tool.Annotations.ReadOnlyHint != canonical.ReadOnly {
			t.Errorf("tool %+v", tool)
		}
		if !canonical.ReadOnly && (tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint) {
			t.Errorf("%s writes files but is not destructive; destructiveHint = %v", tool.Name, tool.Annotations.DestructiveHint)
		}
	}
	if !strings.Contains(string(raw), `"live_state","description":"One Live session: fields (redacted), signals, seq, fingerprint (needs fletch dev)"`) {
		t.Errorf("runtime tools should say they need fletch dev:\n%s", raw)
	}
}

func TestMCPDocsAndSkills(t *testing.T) {
	srv := testMCPServer(t, mcpTestDocs, mcpTestSkills)
	mcptest.ReadResource(srv, "fletch-docs://live-components").AssertOK(t).AssertContains(t, "Keyed lists need a key.")
	mcptest.ReadResource(srv, "fletch-docs://guides/deploy").AssertOK(t).AssertContains(t, "One binary.")
	mcptest.ReadResource(srv, "fletch-docs://notes").AssertRPCError(t, mcp.CodeInvalidParams)
	mcptest.GetPrompt(srv, "live-components", nil).AssertOK(t).AssertContains(t, "# Live\n\nKey every list.")
	if p := mcptest.GetPrompt(srv, "live-components", nil); strings.Contains(p.Text(), "description:") {
		t.Errorf("prompt kept the frontmatter: %q", p.Text())
	}

	c := mcptest.NewClient(t, srv)
	rs, err := c.Resources(context.Background())
	if err != nil || len(rs) != 2 || rs[1].URI != "fletch-docs://live-components" || rs[1].Description != "Live components" || rs[1].MIMEType != "text/markdown" {
		t.Fatalf("resources: %+v %v", rs, err)
	}
	ps, err := c.Prompts(context.Background())
	if err != nil || len(ps) != 1 || ps[0].Description != "Use when building Live pages." {
		t.Fatalf("prompts: %+v %v", ps, err)
	}
}

// TestMCPServesEcosystemDocsAndSkills: an ecosystem module's docs are
// resources under its prefix and its skills are prompts beside Fletch's.
func TestMCPServesEcosystemDocsAndSkills(t *testing.T) {
	sight := ax.Source{
		Module: "github.com/fletchhq/sight", Version: "v0.1.0",
		Docs:   fstest.MapFS{"plugins.md": {Data: []byte("# Sight plugins\n\nInstallers mount routes.\n")}},
		Skills: fstest.MapFS{"sight/SKILL.md": {Data: []byte("---\nname: sight\ndescription: Use when building an admin panel.\n---\n\n# Sight\n\nDeclare resources.\n")}},
	}
	srv, err := newMCPServer("0.1.0", ax.Tools(), stubCall, mcpTestDocs, mcpTestSkills, []ax.Source{sight})
	if err != nil {
		t.Fatal(err)
	}
	mcptest.ReadResource(srv, "fletch-docs://sight/plugins").AssertOK(t).AssertContains(t, "Installers mount routes.")
	mcptest.ReadResource(srv, "fletch-docs://live-components").AssertOK(t)
	mcptest.GetPrompt(srv, "sight", nil).AssertOK(t).AssertContains(t, "# Sight\n\nDeclare resources.")
	mcptest.GetPrompt(srv, "live-components", nil).AssertOK(t)
}

func TestMCPServesTheRealDocsAndSkills(t *testing.T) {
	srv, err := newMCPServer("0.1.0", ax.Tools(), stubCall, docsFS(context.Background()), skillsFS(context.Background()), nil)
	if err != nil {
		t.Fatal(err)
	}
	mcptest.ReadResource(srv, "fletch-docs://cli-and-ax").AssertOK(t).AssertContains(t, "fletch")
	mcptest.GetPrompt(srv, "live-components", nil).AssertOK(t)
}

func TestMCPInspect(t *testing.T) {
	srv := httptest.NewServer(testMCPServer(t, mcpTestDocs, mcpTestSkills).Handler())
	defer srv.Close()
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := mcpCmd(context.Background(), append([]string{"inspect"}, args...), nil, &out, &errOut)
		return code, out.String(), errOut.String()
	}

	code, out, errOut := run(srv.URL)
	if code != 0 || !strings.Contains(out, "fletch 0.1.0 (MCP 2026-07-28)") || !strings.Contains(out, "Tools (") ||
		!strings.Contains(out, "fletch-docs://live-components") || !strings.Contains(out, "live-components()") || !strings.Contains(out, "[read-only]") {
		t.Fatalf("list: %d\n%s\n%s", code, out, errOut)
	}
	code, out, _ = run(srv.URL, "--json", "--protocol", "2025-06-18")
	var l inspectListing
	if code != 0 || json.Unmarshal([]byte(out), &l) != nil || l.Protocol != "2025-06-18" || len(l.Tools) != len(ax.Tools()) || len(l.Resources) != 2 || len(l.Prompts) != 1 {
		t.Fatalf("list --json: %d %s", code, out)
	}
	if code, out, _ = run(srv.URL, "--call", "routes"); code != 0 || !strings.Contains(out, `"pattern": "/"`) {
		t.Fatalf("call: %d %s", code, out)
	}
	if code, out, _ = run(srv.URL, "--call", "logs"); code != 1 || !strings.Contains(out, "dev_not_running") {
		t.Fatalf("tool error: %d %s", code, out)
	}
	if code, out, _ = run(srv.URL, "--read", "fletch-docs://guides/deploy"); code != 0 || out != "# Deploying\n\nOne binary.\n" {
		t.Fatalf("read: %d %q", code, out)
	}
	if code, out, _ = run(srv.URL, "--prompt", "live-components"); code != 0 || !strings.HasPrefix(out, "[user]\n# Live") {
		t.Fatalf("prompt: %d %q", code, out)
	}
	if code, _, errOut = run("not-a-url"); code != 2 || !strings.Contains(errOut, "give an http(s) URL") {
		t.Fatalf("bad target: %d %s", code, errOut)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLETCH_MCP_HELPER", "1")
	if code, out, errOut = run("--call", "docs_search", "--args", `{"query":"x"}`, "--", exe); code != 0 || !strings.Contains(out, `"query": "x"`) {
		t.Fatalf("stdio command: %d %s %s", code, out, errOut)
	}
}

func TestMCPRejectsNonRequestsAndBadIDs(t *testing.T) {
	resps := runMCP(t, testMCPServer(t, nil, nil),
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
