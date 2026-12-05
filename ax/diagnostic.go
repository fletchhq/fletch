// Package ax is Fletch's agent experience layer: the one diagnostic shape
// every tool reports in, the document `fletch ax inspect` returns, and a
// registry that collects what a running app knows about itself. It depends on
// nothing outside the standard library, and no other Fletch module depends on
// it: each subsystem describes itself in its own types and the meta module
// copies them in.
package ax

// Severity ranks a Diagnostic.
type Severity string

// The severities, most severe first.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
)

// FixKind says how a Fix is applied.
type FixKind string

const (
	// FixEdit is an exact insert or replace in a file.
	FixEdit FixKind = "edit"
	// FixCommand is a command to run, such as "fletch gen".
	FixCommand FixKind = "command"
	// FixNone means there is no mechanical fix.
	FixNone FixKind = "none"
)

// Fix is a machine-applicable repair for a Diagnostic.
type Fix struct {
	Kind FixKind `json:"kind"`
	// File, Line, and Col locate an edit; Insert is added there, or Replace
	// is the text there, swapped for With (or, with no With, the line).
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
	Col     int    `json:"col,omitempty"`
	Insert  string `json:"insert,omitempty"`
	Replace string `json:"replace,omitempty"`
	// With is the replacement for Replace when an edit names the old text.
	With string `json:"with,omitempty"`
	// Command is the command for a FixCommand.
	Command string `json:"command,omitempty"`
}

// Diagnostic is the one shape for every problem Fletch reports: `fletch check
// --json`, the dev error page, the live log, and MCP last_error.
type Diagnostic struct {
	Code     string   `json:"code"`
	Severity Severity `json:"severity"`
	File     string   `json:"file"`
	Line     int      `json:"line"`
	Col      int      `json:"col"`
	Message  string   `json:"message"`
	// Hint is one line on what to do next, for a person or an agent.
	Hint string `json:"hint,omitempty"`
	Fix  *Fix   `json:"fix,omitempty"`
	// Doc is a bundled doc id, such as "routing/params", not a URL.
	Doc string `json:"doc,omitempty"`
}
