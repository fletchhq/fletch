package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
)

// toolEnv is what the static tools run against: the working directory's
// app and a place for build output.
type toolEnv struct {
	stderr io.Writer
}

// callTool runs one canonical tool. Static tools run here; runtime tools
// go to the running `fletch dev` over its local socket.
func (e toolEnv) callTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	tool, ok := ax.LookupTool(name)
	if !ok {
		return nil, &ax.ToolError{Code: "unknown_tool", Message: "unknown tool " + name, Hint: "one of " + ax.ToolNames()}
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	if tool.Needs == ax.Runtime {
		return callDev(ctx, ".", name, args)
	}
	v, err := e.static(ctx, name, args)
	if err != nil {
		return nil, err
	}
	return marshalJSON(v)
}

func badArgs(err error) error {
	return &ax.ToolError{Code: "bad_arguments", Message: err.Error()}
}

func (e toolEnv) static(ctx context.Context, name string, args json.RawMessage) (any, error) {
	switch name {
	case "app_info", "routes", "components", "commands", "ax_inspect":
		var a struct {
			Section string `json:"section"`
			Props   bool   `json:"props"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, badArgs(err)
		}
		if name == "components" && a.Props {
			return scanComponents(".", true)
		}
		if name == "ax_inspect" && isStaticSection(a.Section) {
			return staticSection(ctx, a.Section)
		}
		if name == "ax_inspect" && a.Section == "storage" {
			return storageSection(ctx, e.stderr)
		}
		app, err := loadApp(ctx, e.stderr)
		if err != nil {
			return nil, err
		}
		switch name {
		case "routes":
			return app.routes, nil
		case "components":
			return app.components, nil
		case "commands":
			return inspectSection(app.report, "commands")
		case "ax_inspect":
			return inspectSection(app.report, a.Section)
		}
		return appInfo(ctx, app), nil
	case "schema":
		var a struct {
			Table string `json:"table"`
			Live  bool   `json:"live"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, badArgs(err)
		}
		if a.Live {
			b, _ := json.Marshal(map[string]string{"table": a.Table})
			return callDev(ctx, ".", "schema", b)
		}
		return loadSchema(ctx, a.Table)
	case "url_for":
		return urlFor(ctx, e.stderr, args)
	case "db_connections":
		return dbConnections(ctx, e.stderr)
	case "record_rule":
		return recordRule(args)
	case "check":
		var a struct {
			ColdPlugins bool `json:"cold_plugins"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, badArgs(err)
		}
		return runCheck(ctx, e.stderr, checkOptions{coldPlugins: a.ColdPlugins})
	case "state_plan":
		var a struct {
			Baseline string `json:"baseline"`
			All      bool   `json:"all"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, badArgs(err)
		}
		cur, err := scanStateManifest(".")
		if err != nil {
			return nil, err
		}
		base, explicit := a.Baseline, true
		if base == "" {
			base, explicit = filepath.FromSlash(ax.StateManifestFile), false
		}
		plan, err := planAgainst(cur, base, explicit)
		if err == nil && !a.All {
			plan = plan.LiveOnly()
		}
		return plan, err
	case "docs_search":
		var a struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, badArgs(err)
		}
		if strings.TrimSpace(a.Query) == "" {
			return nil, badArgs(errors.New("docs_search needs a query"))
		}
		if a.Limit <= 0 {
			a.Limit = 5
		}
		ix, err := docsIndex(ctx)
		if err != nil {
			return nil, err
		}
		hits := ix.Search(a.Query, a.Limit)
		if hits == nil {
			hits = []ax.DocHit{}
		}
		return hits, nil
	}
	return nil, fmt.Errorf("fletch: no static handler for %s", name)
}

type appInfoResult struct {
	Fletch     string            `json:"fletch"`
	Go         string            `json:"go"`
	Module     string            `json:"module,omitempty"`
	App        bool              `json:"app"`
	Subsystems map[string]string `json:"subsystems"`
	Routes     int               `json:"routes"`
	Components int               `json:"components"`
	Elements   int               `json:"elements"`
}

func appInfo(ctx context.Context, app *appView) appInfoResult {
	info := appInfoResult{
		Fletch: fletch.Version, App: app.fromApp, Subsystems: map[string]string{},
		Routes: len(app.routes), Components: len(app.components), Elements: len(app.report.Elements),
	}
	if ver, err := exec.CommandContext(ctx, "go", "env", "GOVERSION").Output(); err == nil {
		info.Go = strings.TrimSpace(string(ver))
	}
	if app.fromApp {
		info.Module, _ = modulePath()
	}
	for name, s := range app.report.Subsystems {
		info.Subsystems[name] = s.Provider
	}
	return info
}

func marshalJSON(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// devInfoFile is where `fletch dev` records its runtime AX socket.
var devInfoFile = filepath.Join(".fletch", "dev", "ax.json")

type devInfo struct {
	Network string `json:"network"`
	Address string `json:"address"`
	Proxy   string `json:"proxy"`
	PID     int    `json:"pid"`
}

var errNoDev = &ax.ToolError{
	Code:    "dev_not_running",
	Message: "no fletch dev server is running for this app",
	Hint:    "start one with `fletch dev` in the app root, then retry",
}

// callDev sends a runtime tool call to the dev server of the app in dir.
func callDev(ctx context.Context, dir, tool string, args json.RawMessage) (json.RawMessage, error) {
	b, err := os.ReadFile(filepath.Join(dir, devInfoFile))
	if err != nil {
		return nil, errNoDev
	}
	var info devInfo
	if err := json.Unmarshal(b, &info); err != nil || info.Address == "" {
		return nil, errNoDev
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, info.Network, info.Address)
		}},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://fletch-dev/tools/"+tool, bytes.NewReader(args))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, errNoDev
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error *ax.ToolError `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error != nil {
			return nil, e.Error
		}
		return nil, &ax.ToolError{Code: "dev_error", Message: fmt.Sprintf("fletch dev answered %s", resp.Status)}
	}
	return json.RawMessage(bytes.TrimSpace(body)), nil
}

// inspectTool is `fletch inspect <tool> [--json] [--args JSON]`.
func inspectTool(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	name := args[0]
	fl := newFlags("inspect "+name, stderr)
	asJSON := fl.Bool("json", false, "print JSON")
	raw := fl.String("args", "{}", "tool arguments as a JSON object")
	props := fl.Bool("props", false, "components: scan the source and list each component's props")
	all := fl.Bool("all", false, "state_plan: include static views")
	if err := fl.Parse(args[1:]); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if *props || *all {
		var m map[string]any
		if err := json.Unmarshal([]byte(*raw), &m); err != nil || m == nil {
			fmt.Fprintln(stderr, "fletch: --args must be a JSON object")
			return 2
		}
		if *props {
			m["props"] = true
		}
		if *all {
			m["all"] = true
		}
		b, _ := json.Marshal(m)
		*raw = string(b)
	}
	if _, ok := ax.LookupTool(name); !ok {
		fmt.Fprintf(stderr, "fletch: unknown tool %q; tools: %s\n", name, ax.ToolNames())
		return 2
	}
	env := toolEnv{stderr: stderr}
	out, err := env.callTool(ctx, name, json.RawMessage(*raw))
	if err != nil {
		var te *ax.ToolError
		if *asJSON && errors.As(err, &te) {
			b, _ := marshalJSON(map[string]*ax.ToolError{"error": te})
			fmt.Fprintf(stdout, "%s\n", b)
		} else {
			fmt.Fprintln(stderr, "fletch:", err)
		}
		return 1
	}
	if !*asJSON {
		switch name {
		case "routes":
			var routes []ax.RouteInfo
			_ = json.Unmarshal(out, &routes)
			hosted := slices.ContainsFunc(routes, func(r ax.RouteInfo) bool { return r.Host != "" })
			for _, r := range routes {
				if hosted {
					fmt.Fprintf(stdout, "%-6s %-24s %s\n", r.Method, r.Host, r.Pattern)
					continue
				}
				fmt.Fprintf(stdout, "%-6s %s\n", r.Method, r.Pattern)
			}
			return 0
		case "components":
			if *props {
				var details []ax.ComponentDetail
				_ = json.Unmarshal(out, &details)
				printComponentDetails(stdout, details)
				return 0
			}
			var comps []ax.ComponentInfo
			_ = json.Unmarshal(out, &comps)
			for _, c := range comps {
				fmt.Fprintf(stdout, "%-24s %s\n", c.Name, c.Package)
			}
			return 0
		}
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, out, "", "  ") == nil {
		out = pretty.Bytes()
	}
	fmt.Fprintf(stdout, "%s\n", out)
	return 0
}
