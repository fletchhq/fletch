package schema

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Transform adapts a JSON Schema to the subset a provider accepts:
//
//   - "openai" drops format, contentEncoding, minLength, and maxLength,
//     which strict mode rejects. Validate still enforces them on the answer.
//   - "anthropic" drops the numeric, length, and item-count constraints
//     and the formats output_config.format rejects. Validate still
//     enforces them on the answer.
//   - "gemini" inlines every $ref, turns nullable types into nullable:true,
//     upper-cases type names, and keeps only the keywords of the
//     responseSchema subset. A recursive schema is an error.
//
// Any other provider gets raw back unchanged.
func Transform(raw json.RawMessage, provider string) (json.RawMessage, error) {
	switch provider {
	case "openai", "gemini", "anthropic":
	default:
		return raw, nil
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	var out any
	switch provider {
	case "openai":
		out = dropKeys(root, "format", "contentEncoding", "minLength", "maxLength")
	case "anthropic":
		out = anthropicFormats(dropKeys(root, "contentEncoding", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minLength", "maxLength", "minItems", "maxItems"))
	default:
		defs, _ := root["$defs"].(map[string]any)
		g, err := geminiNode(root, defs, 0)
		if err != nil {
			return nil, err
		}
		out = g
	}
	return json.Marshal(out)
}

func dropKeys(v any, keys ...string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if slices.Contains(keys, k) {
				continue
			}
			if k == "properties" || k == "$defs" {
				// Keys here are property names, not keywords.
				props := map[string]any{}
				for pk, pv := range val.(map[string]any) {
					props[pk] = dropKeys(pv, keys...)
				}
				out[k] = props
				continue
			}
			out[k] = dropKeys(val, keys...)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = dropKeys(e, keys...)
		}
		return out
	}
	return v
}

var errRecursive = errors.New("schema: gemini cannot take a recursive schema")

// geminiKeys is the responseSchema subset of the Gemini API.
var geminiKeys = []string{"type", "format", "description", "nullable", "enum", "properties", "required", "items", "minItems", "maxItems", "minimum", "maximum", "anyOf", "propertyOrdering", "minLength", "maxLength", "title"}

func geminiNode(s map[string]any, defs map[string]any, depth int) (map[string]any, error) {
	if depth > 32 {
		return nil, errRecursive
	}
	if ref, ok := s["$ref"].(string); ok {
		name, _ := strings.CutPrefix(ref, "#/$defs/")
		def, ok := defs[name].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("schema: unresolved $ref %s", ref)
		}
		return geminiNode(def, defs, depth+1)
	}
	if alts, ok := s["anyOf"].([]any); ok {
		// anyOf [X, null] is a nullable X.
		var kept []any
		nullable := false
		for _, a := range alts {
			m, _ := a.(map[string]any)
			if t, _ := m["type"].(string); t == "null" && len(m) == 1 {
				nullable = true
				continue
			}
			kept = append(kept, m)
		}
		if len(kept) == 1 {
			out, err := geminiNode(kept[0].(map[string]any), defs, depth+1)
			if err != nil {
				return nil, err
			}
			if nullable {
				out["nullable"] = true
			}
			return out, nil
		}
	}
	out := map[string]any{}
	for k, v := range s {
		if !slices.Contains(geminiKeys, k) {
			continue
		}
		switch k {
		case "type":
			switch t := v.(type) {
			case string:
				out["type"] = strings.ToUpper(t)
			case []any:
				for _, x := range t {
					if x == "null" {
						out["nullable"] = true
					} else if str, ok := x.(string); ok {
						out["type"] = strings.ToUpper(str)
					}
				}
			}
		case "format":
			if f, _ := v.(string); f == "date-time" || f == "enum" {
				out[k] = v
			}
		case "enum":
			var vals []any
			for _, e := range v.([]any) {
				if e != nil {
					vals = append(vals, fmt.Sprint(e))
				}
			}
			out[k] = vals
		case "properties":
			props := map[string]any{}
			for pk, pv := range v.(map[string]any) {
				m, err := geminiNode(pv.(map[string]any), defs, depth+1)
				if err != nil {
					return nil, err
				}
				props[pk] = m
			}
			out[k] = props
		case "items":
			m, err := geminiNode(v.(map[string]any), defs, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = m
		case "anyOf":
			var alts []any
			for _, a := range v.([]any) {
				m, err := geminiNode(a.(map[string]any), defs, depth+1)
				if err != nil {
					return nil, err
				}
				alts = append(alts, m)
			}
			out[k] = alts
		default:
			out[k] = v
		}
	}
	return out, nil
}

// anthropicFormatsOK are the string formats Anthropic structured outputs
// accept.
var anthropicFormatsOK = []string{"date-time", "time", "date", "duration", "email", "hostname", "uri", "ipv4", "ipv6", "uuid"}

func anthropicFormats(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if f, ok := x["format"].(string); ok && !slices.Contains(anthropicFormatsOK, f) {
			delete(x, "format")
		}
		for k, val := range x {
			if k == "format" {
				continue
			}
			x[k] = anthropicFormats(val)
		}
	case []any:
		for i := range x {
			x[i] = anthropicFormats(x[i])
		}
	}
	return v
}
