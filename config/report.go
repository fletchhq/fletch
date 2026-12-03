package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Report records where every loaded value came from. Entry values are
// already masked: a secret entry holds "[REDACTED]" (or "" when empty),
// never the value.
type Report struct {
	Env         string   `json:"env"`
	LoadedFiles []string `json:"loaded_files"`
	Entries     []Entry  `json:"entries"`
}

// Entry is one leaf field of the config struct.
//
// Source is one of: default; yaml:<file> (yaml:<file>#<env> for the env
// section of a Rails-style file); credentials:<file>; dotenv:<file>;
// env:<VAR>; provider:<name>. It is "" when nothing set the field.
type Entry struct {
	Path      string `json:"path"`
	EnvVar    string `json:"env_var,omitempty"`
	Value     string `json:"value"`
	Source    string `json:"source"`
	Secret    bool   `json:"secret"`
	Required  string `json:"required,omitempty"`
	IsDefault bool   `json:"is_default"`
}

// Redacted returns a copy of r with every secret value masked. It does not
// trust the Secret flags alone: an entry whose path has a sensitive name is
// masked and marked secret too, and the password of any URL in any other
// value is masked.
func (r *Report) Redacted() *Report {
	if r == nil {
		return nil
	}
	out := &Report{Env: r.Env, LoadedFiles: slices.Clone(r.LoadedFiles), Entries: slices.Clone(r.Entries)}
	for i := range out.Entries {
		e := &out.Entries[i]
		e.Secret = e.Secret || isSensitivePath(e.Path)
		e.Value = maskIf(redactURLs(e.Value), e.Secret)
	}
	return out
}

// MarshalJSON encodes the redacted report.
func (r Report) MarshalJSON() ([]byte, error) {
	type plain Report
	return json.Marshal((*plain)(r.Redacted()))
}

// Lookup returns the entry for path.
func (r *Report) Lookup(path string) (Entry, bool) {
	if r == nil {
		return Entry{}, false
	}
	i, ok := slices.BinarySearchFunc(r.Entries, path, func(e Entry, p string) int { return strings.Compare(e.Path, p) })
	if !ok {
		return Entry{}, false
	}
	return r.Entries[i], true
}

// FieldError is one problem found while loading.
type FieldError struct {
	Path   string
	EnvVar string
	Source string
	Err    error
}

func (e *FieldError) Error() string {
	var b strings.Builder
	if e.Path != "" {
		b.WriteString(e.Path)
	}
	if e.EnvVar != "" {
		fmt.Fprintf(&b, " (env %s)", e.EnvVar)
	}
	if e.Source != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "from %s", e.Source)
	}
	if b.Len() > 0 {
		b.WriteString(": ")
	}
	b.WriteString(e.Err.Error())
	return strings.TrimSpace(b.String())
}

func (e *FieldError) Unwrap() error { return e.Err }

// ValidationError holds every problem found by one load.
type ValidationError struct {
	Errors []*FieldError
}

func (e *ValidationError) Error() string {
	if len(e.Errors) == 1 {
		return "config: " + e.Errors[0].Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "config: %d problems:", len(e.Errors))
	for _, fe := range e.Errors {
		b.WriteString("\n  - ")
		b.WriteString(fe.Error())
	}
	return b.String()
}

func (e *ValidationError) Unwrap() []error {
	out := make([]error, len(e.Errors))
	for i, fe := range e.Errors {
		out[i] = fe
	}
	return out
}
