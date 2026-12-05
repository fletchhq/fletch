package ax

import (
	"encoding/json"
	"slices"
	"strings"
)

// Needs says what a Tool must have to answer.
type Needs string

const (
	// Static tools work from the source tree and an app build; no app runs.
	Static Needs = "static"
	// Runtime tools ask a running `fletch dev` app.
	Runtime Needs = "runtime"
)

// Tool is one introspection capability. The same name and input schema
// back `fletch inspect <name> --json`, the MCP tool of the same name, and
// the tool table in AGENTS.md.
type Tool struct {
	Name    string
	Summary string
	// Input is a compact JSON Schema for the arguments object.
	Input    json.RawMessage
	ReadOnly bool
	Needs    Needs
}

const noArgs = `{"type":"object","properties":{}}`

var canonicalTools = []Tool{
	{ReadOnly: true, Name: "app_info", Needs: Static, Input: json.RawMessage(noArgs),
		Summary: "Fletch and Go versions, module path, subsystem providers, route and component counts"},
	{ReadOnly: true, Name: "routes", Needs: Static, Input: json.RawMessage(noArgs),
		Summary: "Registered routes: method, pattern, name, input and output types"},
	{ReadOnly: true, Name: "url_for", Needs: Static,
		Input:   json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"params":{"type":"object","additionalProperties":{"type":"string"}},"base":{"type":"string"}},"required":["name"]}`),
		Summary: "The URL of a named route from its parameters, host parameters included; absolute with base, a Host group, or a running fletch dev"},
	{ReadOnly: true, Name: "components", Needs: Static,
		Input:   json.RawMessage(`{"type":"object","properties":{"props":{"type":"boolean"}}}`),
		Summary: "Registered Live and static components; props: every Crest component in source with its exported props"},
	{ReadOnly: true, Name: "commands", Needs: Static, Input: json.RawMessage(noArgs),
		Summary: "The app's command line: built-in commands (serve, migrate, work, routes) and app commands, with flags; run one with fletch <name>"},
	{ReadOnly: true, Name: "live_state", Needs: Runtime,
		Input:   json.RawMessage(`{"type":"object","properties":{"session":{"type":"string"}},"required":["session"]}`),
		Summary: "One Live session: fields (redacted), signals, seq, fingerprint"},
	{ReadOnly: true, Name: "schema", Needs: Static,
		Input:   json.RawMessage(`{"type":"object","properties":{"table":{"type":"string"},"live":{"type":"boolean"}}}`),
		Summary: "Tables, columns, foreign keys, and indexes declared in modules/*/schema.go and database/schema.go, with whether database/migrations/snapshot.json is in sync; live:true reads the dev database instead (needs fletch dev)"},
	{ReadOnly: true, Name: "db_connections", Needs: Static, Input: json.RawMessage(noArgs),
		Summary: "Database connections: driver, DSN with the password redacted, read replica, and pool stats (live with fletch dev)"},
	{ReadOnly: true, Name: "query", Needs: Runtime,
		Input:   json.RawMessage(`{"type":"object","properties":{"sql":{"type":"string"}},"required":["sql"]}`),
		Summary: "Run SQL in a read-only transaction against the dev database (200 rows max)"},
	{ReadOnly: true, Name: "jobs", Needs: Runtime,
		Input:   json.RawMessage(`{"type":"object","properties":{"state":{"enum":["queued","running","failed","scheduled"]}}}`),
		Summary: "Queued, running, and failed jobs, and schedules with their next run"},
	{ReadOnly: true, Name: "logs", Needs: Runtime,
		Input:   json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"},"contains":{"type":"string"},"level":{"enum":["debug","info","warn","error"]},"since":{"type":"string"}}}`),
		Summary: "The last N log lines of the dev app and the dev orchestrator; level keeps lines at or above it, since takes a duration (5m) or an RFC 3339 time"},
	{ReadOnly: true, Name: "browser_logs", Needs: Runtime,
		Input:   json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"},"level":{"enum":["debug","info","warn","error"]},"since":{"type":"string"}}}`),
		Summary: "Browser console output, uncaught errors, and unhandled rejections from pages served by fletch dev"},
	{ReadOnly: true, Name: "last_error", Needs: Runtime, Input: json.RawMessage(noArgs),
		Summary: "The last build or runtime error as a diagnostic"},
	{ReadOnly: true, Name: "check", Needs: Static,
		Input:   json.RawMessage(`{"type":"object","properties":{"cold_plugins":{"type":"boolean"}}}`),
		Summary: "fletch check: route, auth, template, asset, module boundary, schema drift, OpenAPI, and config diagnostics"},
	{ReadOnly: true, Name: "state_plan", Needs: Static,
		Input:   json.RawMessage(`{"type":"object","properties":{"baseline":{"type":"string"},"all":{"type":"boolean"}}}`),
		Summary: "Per Live component: resume, rerender, or remount on deploy, against the state manifest"},
	{ReadOnly: true, Name: "docs_search", Needs: Static,
		Input:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer"}},"required":["query"]}`),
		Summary: "Search the bundled docs for this Fletch version"},
	{Name: "record_rule", Needs: Static,
		Input:   json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"},"rule":{"type":"string"},"globs":{"type":"array","items":{"type":"string"}},"description":{"type":"string"}},"required":["title","rule"]}`),
		Summary: "Record a project rule in .ai/rules/<slug>.md for the files its globs match, and rewrite .ai/rules/index.md"},
	{ReadOnly: true, Name: "ax_inspect", Needs: Static,
		Input:   json.RawMessage(`{"type":"object","properties":{"section":{"enum":["all","subsystems","routes","live","components","jobs","pubsub","storage","config","assets","images","elements","commands","admin","hosts","db_connections","modules","schema","openapi"]}}}`),
		Summary: "One section of fletch ax inspect, or all of them: subsystem providers, routes, Live pages, job kinds and schedules, pub/sub topics, storage disks, redacted config, asset pipeline, image presets, Crest elements, app commands, database connections, modules with their tables, routes, jobs, topics, and policies, the declared schema, and the OpenAPI document"},
}

// Tools lists the canonical tools in a fixed order.
func Tools() []Tool { return slices.Clone(canonicalTools) }

// LookupTool finds a canonical tool by name.
func LookupTool(name string) (Tool, bool) {
	i := slices.IndexFunc(canonicalTools, func(t Tool) bool { return t.Name == name })
	if i < 0 {
		return Tool{}, false
	}
	return canonicalTools[i], true
}

// Tools lists the tools the registry serves: the canonical set.
func (r *Registry) Tools() []Tool { return Tools() }

// Tool finds a tool the registry serves.
func (r *Registry) Tool(name string) (Tool, bool) { return LookupTool(name) }

// ToolError is a tool failure an agent can act on, such as a runtime tool
// called with no dev server running.
type ToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func (e *ToolError) Error() string {
	if e.Hint == "" {
		return e.Message
	}
	return e.Message + " (" + e.Hint + ")"
}

// ToolNames joins the canonical tool names, for usage text.
func ToolNames() string {
	names := make([]string, len(canonicalTools))
	for i, t := range canonicalTools {
		names[i] = t.Name
	}
	return strings.Join(names, ", ")
}
