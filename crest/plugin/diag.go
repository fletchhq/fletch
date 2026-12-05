package plugin

import "github.com/fletchhq/fletch/crest/ast"

// Severity of a diagnostic.
type Severity string

// The severities, most severe first.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
)

// Diagnostic is the one diagnostic shape shared by crest check --json,
// fletch check --json, the dev error page, and MCP.
type Diagnostic struct {
	Code     string   `json:"code"`
	Severity Severity `json:"severity"`
	File     string   `json:"file"`
	Line     int      `json:"line"`
	Col      int      `json:"col"`
	Message  string   `json:"message"`
	Fix      *Fix     `json:"fix,omitempty"`
	Doc      string   `json:"doc,omitempty"`
}

// Fix is a machine-applicable remedy. Kind is "edit", "command", or "none".
// An edit either inserts Insert at Line:Col, or replaces the text Replace
// that starts there with With.
type Fix struct {
	Kind    string `json:"kind"`
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
	Col     int    `json:"col,omitempty"`
	Insert  string `json:"insert,omitempty"`
	Replace string `json:"replace,omitempty"`
	With    string `json:"with,omitempty"`
	Command string `json:"command,omitempty"`
}

// DiagnosticAt builds a diagnostic positioned at pos.
func DiagnosticAt(code string, sev Severity, pos ast.Pos, msg string) Diagnostic {
	return Diagnostic{Code: code, Severity: sev, File: pos.File, Line: pos.Line, Col: pos.Col, Message: msg}
}
