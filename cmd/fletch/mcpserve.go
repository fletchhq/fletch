package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/fletchhq/aikit/mcp"
	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
)

// docsURIScheme names the docs as MCP resources: fletch-docs://<doc path
// without .md> for Fletch's, fletch-docs://<prefix>/<path> for an ecosystem
// module's.
const docsURIScheme = "fletch-docs://"

// axTool serves one canonical ax tool through ai/mcp.
type axTool struct {
	tool ax.Tool
	call func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error)
}

func (t axTool) Name() string { return t.tool.Name }

func (t axTool) Description() string {
	if t.tool.Needs == ax.Runtime {
		return t.tool.Summary + " (needs fletch dev)"
	}
	return t.tool.Summary
}

func (t axTool) InputSchema() json.RawMessage { return t.tool.Input }
func (t axTool) ReadOnly() bool               { return t.tool.ReadOnly }
func (t axTool) Destructive() bool            { return false }

// Call reports a failure as the {"error": {code, message, hint}} text agents
// already parse from `fletch inspect --json`.
func (t axTool) Call(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	out, err := t.call(ctx, t.tool.Name, args)
	if err != nil {
		var te *ax.ToolError
		if !errors.As(err, &te) {
			te = &ax.ToolError{Code: "tool_failed", Message: err.Error()}
		}
		return nil, toolErrorText{te}
	}
	return out, nil
}

type toolErrorText struct{ te *ax.ToolError }

func (e toolErrorText) Error() string {
	b, _ := marshalJSON(map[string]*ax.ToolError{"error": e.te})
	return string(b)
}

// newMCPServer is the server `fletch mcp` runs: the canonical tools, the
// docs as resources, and the topic skills as prompts, Fletch's and those of
// the ecosystem modules in sources.
func newMCPServer(version string, tools []ax.Tool, call func(context.Context, string, json.RawMessage) (json.RawMessage, error), docs, skills fs.FS, sources []ax.Source) (*mcp.Server, error) {
	handlers := make([]mcp.ToolHandler, len(tools))
	for i, t := range tools {
		handlers[i] = axTool{tool: t, call: call}
	}
	opts := []mcp.ServerOption{mcp.WithTools(handlers...)}
	var rs []mcp.Resource
	if docs != nil {
		core, err := docResources(docs, "")
		if err != nil {
			return nil, err
		}
		rs = append(rs, core...)
	}
	for _, src := range sources {
		if src.Docs == nil {
			continue
		}
		more, err := docResources(src.Docs, src.DocPrefix())
		if err != nil {
			return nil, err
		}
		rs = append(rs, more...)
	}
	if len(rs) > 0 {
		opts = append(opts, mcp.WithResources(rs...))
	}
	if skills != nil {
		ps, err := skillPrompts(skills, sources)
		if err != nil {
			return nil, err
		}
		opts = append(opts, mcp.WithPrompts(ps...))
	}
	return mcp.NewServer(ax.MCPServerName, version, opts...), nil
}

// docResources lists the .md files of docs, named under prefix when one is
// given.
func docResources(docs fs.FS, prefix string) ([]mcp.Resource, error) {
	var out []mcp.Resource
	err := fs.WalkDir(docs, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".md" {
			return err
		}
		b, err := fs.ReadFile(docs, p)
		if err != nil {
			return err
		}
		id := strings.TrimSuffix(p, ".md")
		if prefix != "" {
			id = prefix + "/" + id
		}
		out = append(out, mcp.Resource{
			URI: docsURIScheme + id, Name: id, Description: docTitle(b), MIMEType: "text/markdown",
			Read: func(context.Context) ([]byte, error) { return fs.ReadFile(docs, p) },
		})
		return nil
	})
	return out, err
}

func docTitle(md []byte) string {
	for line := range strings.Lines(string(md)) {
		if t, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
			return t
		}
	}
	return ""
}

func skillPrompts(skills fs.FS, sources []ax.Source) ([]mcp.Prompt, error) {
	set, err := ax.LoadSkillSet(skills, sources)
	if err != nil {
		return nil, err
	}
	loaded := set.Skills
	out := make([]mcp.Prompt, len(loaded))
	for i, s := range loaded {
		body := s.Source
		if rest, ok := strings.CutPrefix(body, "---\n"); ok {
			if _, after, ok := strings.Cut(rest, "\n---\n"); ok {
				body = after
			}
		}
		body = strings.TrimSpace(body)
		out[i] = mcp.Prompt{Name: s.Name, Description: s.Description,
			Get: func(context.Context, map[string]string) ([]mcp.PromptMessage, error) {
				return []mcp.PromptMessage{{Role: "user", Text: body}}, nil
			}}
	}
	return out, nil
}

// mcpCmd is `fletch mcp` (serve stdio) and `fletch mcp inspect`.
func mcpCmd(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "inspect" {
		return mcpInspect(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	env := toolEnv{stderr: stderr}
	sources, _ := ecosystemSources(ctx)
	srv, err := newMCPServer(fletch.Version, ax.Tools(), env.callTool, docsFS(ctx), skillsFS(ctx), sources)
	if err != nil {
		fmt.Fprintln(stderr, "fletch mcp:", err)
		return 1
	}
	if err := srv.ServeStdio(ctx, stdin, stdout); err != nil {
		fmt.Fprintln(stderr, "fletch mcp:", err)
		return 1
	}
	return 0
}

const mcpInspectUsage = `usage: fletch mcp inspect <url> [flags]
       fletch mcp inspect [flags] -- <command> [args...]

Connect to an MCP server over Streamable HTTP or stdio and list its tools,
resources, resource templates, and prompts, or act on one:

  --call <tool> [--args '{...}']        call a tool
  --read <uri>                          read a resource
  --prompt <name> [--prompt-args '{}']  render a prompt
  --bearer-env <VAR>                    send the token in $VAR as a Bearer token
  --protocol <version>                  ask for this MCP revision first
  --json                                print JSON`

func mcpInspect(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("mcp inspect", stderr)
	asJSON := fl.Bool("json", false, "print JSON")
	call := fl.String("call", "", "tool to call")
	callArgs := fl.String("args", "{}", "tool arguments as a JSON object")
	read := fl.String("read", "", "resource URI to read")
	prompt := fl.String("prompt", "", "prompt to render")
	promptArgs := fl.String("prompt-args", "{}", "prompt arguments as a JSON object of strings")
	bearerEnv := fl.String("bearer-env", "", "environment variable holding a bearer token")
	protocol := fl.String("protocol", "", "MCP revision to ask for first")
	isCommand := slices.Contains(args, "--")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() == 0 {
		fmt.Fprintln(stderr, mcpInspectUsage)
		return 2
	}
	target := fl.Args()
	if !isCommand && (len(target) != 1 || !(strings.HasPrefix(target[0], "http://") || strings.HasPrefix(target[0], "https://"))) {
		fmt.Fprintln(stderr, "fletch mcp inspect: give an http(s) URL, or -- and a command")
		fmt.Fprintln(stderr, mcpInspectUsage)
		return 2
	}
	opts := []mcp.ClientOption{mcp.WithClientInfo("fletch-mcp-inspect", fletch.Version)}
	if *protocol != "" {
		opts = append(opts, mcp.WithProtocolVersion(*protocol))
	}
	if *bearerEnv != "" {
		tok := os.Getenv(*bearerEnv)
		if tok == "" {
			fmt.Fprintf(stderr, "fletch mcp inspect: $%s is empty\n", *bearerEnv)
			return 2
		}
		opts = append(opts, mcp.WithBearer(func(context.Context) (string, error) { return tok, nil }))
	}
	var c *mcp.Client
	var err error
	if isCommand {
		cmd := exec.CommandContext(ctx, target[0], target[1:]...)
		cmd.Stderr = stderr
		c, err = mcp.Exec(ctx, cmd, opts...)
	} else {
		c, err = mcp.Dial(ctx, target[0], opts...)
	}
	if err != nil {
		fmt.Fprintln(stderr, "fletch mcp inspect:", err)
		return 1
	}
	defer c.Close()

	switch {
	case *call != "":
		return inspectCall(ctx, c, *call, *callArgs, *asJSON, stdout, stderr)
	case *read != "":
		return inspectRead(ctx, c, *read, *asJSON, stdout, stderr)
	case *prompt != "":
		return inspectPrompt(ctx, c, *prompt, *promptArgs, *asJSON, stdout, stderr)
	}
	return inspectList(ctx, c, *asJSON, stdout, stderr)
}

type inspectListing struct {
	Server    string           `json:"server"`
	Version   string           `json:"version"`
	Protocol  string           `json:"protocol"`
	Tools     []listedTool     `json:"tools"`
	Resources []listedResource `json:"resources"`
	Templates []listedResource `json:"resource_templates"`
	Prompts   []listedPrompt   `json:"prompts"`
}

type listedTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	ReadOnly    bool            `json:"read_only"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type listedResource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mime_type,omitempty"`
}

type listedPrompt struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Args        []mcp.PromptArg `json:"args,omitempty"`
}

// inspectList lists everything the server offers; a list method the server
// does not implement counts as empty.
func inspectList(ctx context.Context, c *mcp.Client, asJSON bool, stdout, stderr io.Writer) int {
	info := c.Info()
	l := inspectListing{Server: info.Name, Version: info.Version, Protocol: info.Protocol,
		Tools: []listedTool{}, Resources: []listedResource{}, Templates: []listedResource{}, Prompts: []listedPrompt{}}
	tools, err := c.Tools(ctx)
	if err != nil && !methodMissing(err) {
		fmt.Fprintln(stderr, "fletch mcp inspect: tools/list:", err)
		return 1
	}
	for _, t := range tools {
		l.Tools = append(l.Tools, listedTool{Name: t.Name(), Description: t.Description(), ReadOnly: t.ReadOnly(), InputSchema: t.InputSchema()})
	}
	rs, err := c.Resources(ctx)
	if err != nil && !methodMissing(err) {
		fmt.Fprintln(stderr, "fletch mcp inspect: resources/list:", err)
		return 1
	}
	for _, r := range rs {
		l.Resources = append(l.Resources, listedResource{URI: r.URI, Name: r.Name, Description: r.Description, MIMEType: r.MIMEType})
	}
	ts, err := c.ResourceTemplates(ctx)
	if err != nil && !methodMissing(err) {
		fmt.Fprintln(stderr, "fletch mcp inspect: resources/templates/list:", err)
		return 1
	}
	for _, t := range ts {
		l.Templates = append(l.Templates, listedResource{URI: t.URITemplate, Name: t.Name, Description: t.Description, MIMEType: t.MIMEType})
	}
	ps, err := c.Prompts(ctx)
	if err != nil && !methodMissing(err) {
		fmt.Fprintln(stderr, "fletch mcp inspect: prompts/list:", err)
		return 1
	}
	for _, p := range ps {
		l.Prompts = append(l.Prompts, listedPrompt{Name: p.Name, Description: p.Description, Args: p.Args})
	}
	if asJSON {
		return writeValue(stdout, stderr, l)
	}
	fmt.Fprintf(stdout, "%s %s (MCP %s)\n", l.Server, l.Version, l.Protocol)
	fmt.Fprintf(stdout, "\nTools (%d)\n", len(l.Tools))
	for _, t := range l.Tools {
		ro := ""
		if t.ReadOnly {
			ro = " [read-only]"
		}
		fmt.Fprintf(stdout, "  %-24s %s%s\n", t.Name, oneLine(t.Description), ro)
	}
	fmt.Fprintf(stdout, "\nResources (%d)\n", len(l.Resources))
	for _, r := range l.Resources {
		fmt.Fprintf(stdout, "  %-40s %s\n", r.URI, oneLine(r.Description))
	}
	if len(l.Templates) > 0 {
		fmt.Fprintf(stdout, "\nResource templates (%d)\n", len(l.Templates))
		for _, r := range l.Templates {
			fmt.Fprintf(stdout, "  %-40s %s\n", r.URI, oneLine(r.Description))
		}
	}
	fmt.Fprintf(stdout, "\nPrompts (%d)\n", len(l.Prompts))
	for _, p := range l.Prompts {
		var names []string
		for _, a := range p.Args {
			n := a.Name
			if !a.Required {
				n += "?"
			}
			names = append(names, n)
		}
		fmt.Fprintf(stdout, "  %-24s %s\n", p.Name+"("+strings.Join(names, ", ")+")", oneLine(p.Description))
	}
	return 0
}

func methodMissing(err error) bool {
	var re *mcp.RPCError
	return errors.As(err, &re) && re.Code == mcp.CodeMethodNotFound
}

func oneLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 100 {
		s = s[:97] + "..."
	}
	return s
}

func inspectCall(ctx context.Context, c *mcp.Client, name, rawArgs string, asJSON bool, stdout, stderr io.Writer) int {
	if !json.Valid([]byte(rawArgs)) || !strings.HasPrefix(strings.TrimSpace(rawArgs), "{") {
		fmt.Fprintln(stderr, "fletch mcp inspect: --args must be a JSON object")
		return 2
	}
	res, err := c.CallTool(ctx, name, json.RawMessage(rawArgs))
	if err != nil {
		fmt.Fprintln(stderr, "fletch mcp inspect:", err)
		return 1
	}
	if asJSON {
		if code := writeValue(stdout, stderr, res); code != 0 {
			return code
		}
	} else {
		fmt.Fprintln(stdout, prettyText(res.Text()))
	}
	if res.IsError {
		return 1
	}
	return 0
}

func inspectRead(ctx context.Context, c *mcp.Client, uri string, asJSON bool, stdout, stderr io.Writer) int {
	cs, err := c.ReadResource(ctx, uri)
	if err != nil {
		fmt.Fprintln(stderr, "fletch mcp inspect:", err)
		return 1
	}
	if asJSON {
		type item struct {
			URI      string `json:"uri"`
			MIMEType string `json:"mime_type,omitempty"`
			Text     string `json:"text"`
		}
		out := make([]item, len(cs))
		for i, rc := range cs {
			out[i] = item{URI: rc.URI, MIMEType: rc.MIMEType, Text: string(rc.Data)}
		}
		return writeValue(stdout, stderr, out)
	}
	for _, rc := range cs {
		if !textualData(rc.Data) {
			fmt.Fprintf(stdout, "<%d bytes of %s>\n", len(rc.Data), rc.MIMEType)
			continue
		}
		fmt.Fprintln(stdout, strings.TrimRight(string(rc.Data), "\n"))
	}
	return 0
}

func textualData(b []byte) bool { return utf8.Valid(b) && !bytes.ContainsRune(b, 0) }

func inspectPrompt(ctx context.Context, c *mcp.Client, name, rawArgs string, asJSON bool, stdout, stderr io.Writer) int {
	var args map[string]string
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		fmt.Fprintln(stderr, "fletch mcp inspect: --prompt-args must be a JSON object of strings")
		return 2
	}
	msgs, err := c.GetPrompt(ctx, name, args)
	if err != nil {
		fmt.Fprintln(stderr, "fletch mcp inspect:", err)
		return 1
	}
	if asJSON {
		type msg struct {
			Role string `json:"role"`
			Text string `json:"text"`
		}
		out := make([]msg, len(msgs))
		for i, m := range msgs {
			out[i] = msg{m.Role, m.Text}
		}
		return writeValue(stdout, stderr, out)
	}
	for _, m := range msgs {
		fmt.Fprintf(stdout, "[%s]\n%s\n", m.Role, m.Text)
	}
	return 0
}

func prettyText(s string) string {
	var pretty bytes.Buffer
	if json.Indent(&pretty, []byte(s), "", "  ") == nil {
		return pretty.String()
	}
	return s
}
