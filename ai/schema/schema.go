// Package schema builds JSON Schemas from Go types for tool inputs and
// structured output, validates JSON against them, and adapts them to the
// subsets each model provider accepts.
//
// Field names come from the json tag, constraints from the validate tag
// (min, max, oneof, required: the same mapping fletch gen openapi uses),
// and descriptions from the desc tag.
package schema

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Schema is a JSON Schema with a name, ready to send to a model and to
// validate its answer.
type Schema struct {
	// Name identifies the schema to providers that need one, such as the
	// OpenAI json_schema name. It matches ^[a-zA-Z0-9_-]+$.
	Name        string
	Description string
	// JSON is the schema in the strict profile: every property required,
	// optional properties nullable, and no additional properties.
	JSON json.RawMessage

	root map[string]any
}

// Options selects the profile Generate emits.
type Options struct {
	// Strict makes every property required, encodes optional ones as
	// nullable, and closes every object with additionalProperties:false.
	// Without it, required and nullable follow the OpenAPI rules of
	// fletch gen openapi.
	Strict bool
}

var cache sync.Map // reflect.Type -> *Schema

// For returns the strict schema of T, built once per type.
func For[T any]() (*Schema, error) {
	return Of(reflect.TypeFor[T]())
}

// Of returns the strict schema of t, built once per type.
func Of(t reflect.Type) (*Schema, error) {
	if s, ok := cache.Load(t); ok {
		return s.(*Schema), nil
	}
	m, err := Generate(t, Options{Strict: true})
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	s := &Schema{Name: nameOf(t), JSON: b, root: m}
	actual, _ := cache.LoadOrStore(t, s)
	return actual.(*Schema), nil
}

// New wraps a hand-written JSON Schema.
func New(name string, raw json.RawMessage) (*Schema, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("schema: %s: %w", name, err)
	}
	return &Schema{Name: name, JSON: raw, root: m}, nil
}

func nameOf(t reflect.Type) string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	n := t.Name()
	if i := strings.IndexByte(n, '['); i >= 0 {
		n = n[:i]
	}
	var b strings.Builder
	for _, r := range n {
		if r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "output"
	}
	return b.String()
}

// Generate returns the JSON Schema of t as a map. Struct types reached
// again while they are being built become $ref entries under $defs.
func Generate(t reflect.Type, o Options) (map[string]any, error) {
	g := &generator{opts: o, building: map[reflect.Type]bool{}, recursive: map[reflect.Type]bool{}, defs: map[string]any{}}
	s := g.schemaFor(t)
	if g.err != nil {
		return nil, g.err
	}
	if len(g.recursive) > 0 {
		// Build each recursive type once more as a definition.
		for rt := range g.recursive {
			g.defs[nameOf(rt)] = g.structSchema(rt)
		}
		s["$defs"] = g.defs
	}
	return s, g.err
}

type generator struct {
	opts      Options
	building  map[reflect.Type]bool
	recursive map[reflect.Type]bool
	defs      map[string]any
	err       error
}

var (
	timeType     = reflect.TypeFor[time.Time]()
	durationType = reflect.TypeFor[time.Duration]()
	rawType      = reflect.TypeFor[json.RawMessage]()
)

func (g *generator) schemaFor(t reflect.Type) map[string]any {
	switch t {
	case timeType:
		return map[string]any{"type": "string", "format": "date-time"}
	case durationType:
		return map[string]any{"type": "integer", "format": "int64"}
	case rawType:
		return map[string]any{}
	}
	switch t.Kind() {
	case reflect.Pointer:
		return g.nullable(g.schemaFor(t.Elem()))
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int64:
		return map[string]any{"type": "integer", "format": "int64"}
	case reflect.Int8, reflect.Int16, reflect.Int32:
		return map[string]any{"type": "integer", "format": "int32"}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return map[string]any{"type": "integer", "minimum": 0}
	case reflect.Float32:
		return map[string]any{"type": "number", "format": "float"}
	case reflect.Float64:
		return map[string]any{"type": "number", "format": "double"}
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 && t.Kind() == reflect.Slice {
			return map[string]any{"type": "string", "contentEncoding": "base64"}
		}
		return map[string]any{"type": "array", "items": g.schemaFor(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": g.schemaFor(t.Elem())}
	case reflect.Interface:
		return map[string]any{}
	case reflect.Struct:
		if g.building[t] {
			g.recursive[t] = true
			return map[string]any{"$ref": "#/$defs/" + nameOf(t)}
		}
		g.building[t] = true
		s := g.structSchema(t)
		delete(g.building, t)
		return s
	}
	if g.err == nil {
		g.err = fmt.Errorf("schema: %s has no JSON Schema", t)
	}
	return map[string]any{}
}

type field struct {
	name     string
	schema   map[string]any
	required bool
}

func (g *generator) structSchema(t reflect.Type) map[string]any {
	building := g.building[t]
	g.building[t] = true
	fields := g.fields(t)
	if !building {
		delete(g.building, t)
	}
	props := map[string]any{}
	var req []string
	for _, f := range fields {
		props[f.name] = f.schema
		if f.required || g.opts.Strict {
			req = append(req, f.name)
		}
	}
	s := map[string]any{"type": "object", "properties": props}
	if len(req) > 0 {
		if !g.opts.Strict {
			slices.Sort(req)
		}
		s["required"] = req
	}
	if g.opts.Strict {
		s["additionalProperties"] = false
	}
	if len(fields) == 0 && !g.opts.Strict {
		delete(s, "properties")
	}
	return s
}

func (g *generator) fields(t reflect.Type) []field {
	var out []field
	for i := range t.NumField() {
		sf := t.Field(i)
		jt, hasJSON := sf.Tag.Lookup("json")
		name, opts, _ := strings.Cut(jt, ",")
		if name == "-" && opts == "" {
			continue
		}
		if sf.Anonymous && name == "" {
			ft := sf.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				out = append(out, g.fields(ft)...)
				continue
			}
		}
		if !sf.IsExported() {
			continue
		}
		if !hasJSON || name == "" {
			name = sf.Name
		}
		ptr := sf.Type.Kind() == reflect.Pointer
		required := !ptr && !strings.Contains(opts, "omitempty")
		v, hasValidate := sf.Tag.Lookup("validate")
		if hasValidate {
			required = strings.Contains(","+v+",", ",required,")
		}
		var s map[string]any
		if g.opts.Strict {
			base := sf.Type
			if ptr {
				base = base.Elem()
			}
			s = g.schemaFor(base)
			if hasValidate {
				s = applyValidate(s, v)
			}
			if !required {
				s = g.nullable(s)
			}
		} else {
			s = g.schemaFor(sf.Type)
			if hasValidate {
				s = applyValidate(s, v)
			}
		}
		if d := sf.Tag.Get("desc"); d != "" {
			s = withDescription(s, d)
		}
		out = append(out, field{name: name, schema: s, required: required})
	}
	return out
}

func withDescription(s map[string]any, d string) map[string]any {
	out := make(map[string]any, len(s)+1)
	for k, v := range s {
		out[k] = v
	}
	out["description"] = d
	return out
}

// nullable admits null as well as s, matching fletch gen openapi. In the
// strict profile an enum also lists null, so a null answer validates.
func (g *generator) nullable(s map[string]any) map[string]any {
	if _, ref := s["$ref"]; ref {
		return map[string]any{"anyOf": []any{s, map[string]any{"type": "null"}}}
	}
	out := map[string]any{}
	for k, v := range s {
		out[k] = v
	}
	switch t := out["type"].(type) {
	case string:
		out["type"] = []any{t, "null"}
	case nil:
		return out
	}
	if e, ok := out["enum"].([]any); ok && g.opts.Strict {
		out["enum"] = append(append([]any{}, e...), nil)
	}
	return out
}

// applyValidate maps validate tag rules to JSON Schema keywords. It is a
// copy of applyValidate in cmd/fletch/openapi.go; the golden test in
// testdata/validate.golden.json keeps the two identical.
func applyValidate(s map[string]any, tag string) map[string]any {
	out := map[string]any{}
	for k, v := range s {
		out[k] = v
	}
	if _, ref := out["$ref"]; ref {
		return out
	}
	typ, _ := out["type"].(string)
	for _, part := range strings.Split(tag, ",") {
		name, arg, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch name {
		case "min", "max":
			n, err := strconv.ParseFloat(arg, 64)
			if err != nil {
				continue
			}
			switch typ {
			case "string":
				out[map[string]string{"min": "minLength", "max": "maxLength"}[name]] = int(n)
			case "array":
				out[map[string]string{"min": "minItems", "max": "maxItems"}[name]] = int(n)
			case "integer", "number":
				out[map[string]string{"min": "minimum", "max": "maximum"}[name]] = n
			}
		case "oneof":
			var vals []any
			for _, f := range strings.Fields(arg) {
				if typ == "integer" || typ == "number" {
					if n, err := strconv.ParseFloat(f, 64); err == nil {
						vals = append(vals, n)
					}
					continue
				}
				vals = append(vals, f)
			}
			if len(vals) > 0 {
				out["enum"] = vals
			}
		}
	}
	return out
}
