package schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

// Problem is one way a JSON value breaks a schema.
type Problem struct {
	// Path is a JSON Pointer to the value, "" for the root.
	Path    string
	Message string
}

// ValidationError lists every problem Validate found.
type ValidationError struct {
	Problems []Problem
}

func (e *ValidationError) Error() string {
	var b strings.Builder
	b.WriteString("schema: ")
	for i, p := range e.Problems {
		if i > 0 {
			b.WriteString("; ")
		}
		if p.Path != "" {
			b.WriteString(p.Path + ": ")
		}
		b.WriteString(p.Message)
	}
	return b.String()
}

// Validate checks data against s. A syntax error or a value that breaks
// the schema returns a *ValidationError.
func (s *Schema) Validate(data []byte) error {
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return &ValidationError{Problems: []Problem{{Message: "invalid JSON: " + err.Error()}}}
	}
	if dec.More() {
		return &ValidationError{Problems: []Problem{{Message: "invalid JSON: data after the value"}}}
	}
	vd := validator{root: s.root}
	vd.check(s.root, v, "", 0)
	if len(vd.problems) > 0 {
		return &ValidationError{Problems: vd.problems}
	}
	return nil
}

// Decode strips a Markdown code fence from text, validates the JSON against
// s, and unmarshals it into a T.
func Decode[T any](s *Schema, text string) (T, error) {
	var out T
	raw := []byte(StripFence(text))
	if err := s.Validate(raw); err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, &ValidationError{Problems: []Problem{{Message: err.Error()}}}
	}
	return out, nil
}

// StripFence returns the body of a ```json fenced block, or text trimmed.
func StripFence(text string) string {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "```") {
		return t
	}
	t = strings.TrimPrefix(t, "```")
	if nl := strings.IndexByte(t, '\n'); nl >= 0 {
		t = t[nl+1:]
	}
	t = strings.TrimSuffix(strings.TrimSpace(t), "```")
	return strings.TrimSpace(t)
}

type validator struct {
	root     map[string]any
	problems []Problem
}

func (vd *validator) fail(path, format string, args ...any) {
	vd.problems = append(vd.problems, Problem{Path: path, Message: fmt.Sprintf(format, args...)})
}

func (vd *validator) check(s map[string]any, v any, path string, depth int) {
	if depth > 64 {
		vd.fail(path, "schema nests too deeply")
		return
	}
	if ref, ok := s["$ref"].(string); ok {
		def := vd.resolve(ref)
		if def == nil {
			vd.fail(path, "unresolved $ref %s", ref)
			return
		}
		vd.check(def, v, path, depth+1)
		return
	}
	if alts, ok := s["anyOf"].([]any); ok {
		for _, alt := range alts {
			m, _ := alt.(map[string]any)
			sub := validator{root: vd.root}
			sub.check(m, v, path, depth+1)
			if len(sub.problems) == 0 {
				return
			}
		}
		vd.fail(path, "matches no allowed alternative")
		return
	}
	if t, ok := s["type"]; ok && !typeMatches(t, v) {
		vd.fail(path, "want %s, got %s", typeString(t), jsonType(v))
		return
	}
	if e, ok := s["enum"].([]any); ok && !slices.ContainsFunc(e, func(x any) bool { return jsonEqual(x, v) }) {
		vd.fail(path, "must be one of %s", enumString(e))
	}
	switch x := v.(type) {
	case string:
		n := utf8.RuneCountInString(x)
		if m, ok := num(s["minLength"]); ok && float64(n) < m {
			vd.fail(path, "length %d is under the minimum %v", n, m)
		}
		if m, ok := num(s["maxLength"]); ok && float64(n) > m {
			vd.fail(path, "length %d is over the maximum %v", n, m)
		}
	case json.Number:
		f, _ := x.Float64()
		if m, ok := num(s["minimum"]); ok && f < m {
			vd.fail(path, "%v is under the minimum %v", x, m)
		}
		if m, ok := num(s["maximum"]); ok && f > m {
			vd.fail(path, "%v is over the maximum %v", x, m)
		}
	case []any:
		if m, ok := num(s["minItems"]); ok && float64(len(x)) < m {
			vd.fail(path, "%d items is under the minimum %v", len(x), m)
		}
		if m, ok := num(s["maxItems"]); ok && float64(len(x)) > m {
			vd.fail(path, "%d items is over the maximum %v", len(x), m)
		}
		if items, ok := s["items"].(map[string]any); ok {
			for i, it := range x {
				vd.check(items, it, fmt.Sprintf("%s/%d", path, i), depth+1)
			}
		}
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		for _, r := range asStrings(s["required"]) {
			if _, ok := x[r]; !ok {
				vd.fail(path+"/"+pointerEscape(r), "is required")
			}
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			p := path + "/" + pointerEscape(k)
			if ps, ok := props[k].(map[string]any); ok {
				vd.check(ps, x[k], p, depth+1)
				continue
			}
			switch ap := s["additionalProperties"].(type) {
			case bool:
				if !ap {
					vd.fail(p, "is not an allowed property")
				}
			case map[string]any:
				vd.check(ap, x[k], p, depth+1)
			}
		}
	}
}

func (vd *validator) resolve(ref string) map[string]any {
	name, ok := strings.CutPrefix(ref, "#/$defs/")
	if !ok {
		return nil
	}
	defs, _ := vd.root["$defs"].(map[string]any)
	m, _ := defs[name].(map[string]any)
	return m
}

func typeMatches(t, v any) bool {
	switch t := t.(type) {
	case string:
		return oneType(t, v)
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok && oneType(s, v) {
				return true
			}
		}
		return false
	case []string:
		for _, s := range t {
			if oneType(s, v) {
				return true
			}
		}
		return false
	}
	return true
}

func oneType(t string, v any) bool {
	switch t {
	case "null":
		return v == nil
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		f, err := n.Float64()
		return err == nil && f == math.Trunc(f)
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	}
	return false
}

func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

func typeString(t any) string {
	if s, ok := t.(string); ok {
		return s
	}
	b, _ := json.Marshal(t)
	return string(b)
}

func enumString(e []any) string {
	b, _ := json.Marshal(e)
	return string(b)
}

// jsonEqual compares a schema value (decoded without UseNumber, or built in
// Go) with a value decoded with UseNumber.
func jsonEqual(schemaVal, v any) bool {
	if n, ok := v.(json.Number); ok {
		f, err := n.Float64()
		if err != nil {
			return false
		}
		s, ok := num(schemaVal)
		return ok && s == f
	}
	return reflect.DeepEqual(schemaVal, v)
}

func num(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func asStrings(v any) []string {
	switch r := v.(type) {
	case []string:
		return r
	case []any:
		out := make([]string, 0, len(r))
		for _, x := range r {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func pointerEscape(s string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(s)
}
