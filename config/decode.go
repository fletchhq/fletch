package config

import (
	"encoding"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
	secretType          = reflect.TypeFor[Secret]()
	urlType             = reflect.TypeFor[URL]()
	durationType        = reflect.TypeFor[time.Duration]()
)

// ErrRequired wraps every missing required value.
var ErrRequired = errors.New("required value is not set")

type decoder struct {
	o       *options
	src     *sources
	entries []Entry
	issues  []*FieldError
	// touched records that a non-default source set a value, so a nil
	// pointer-to-struct is only allocated when something configures it.
	touched bool
}

// fieldInfo is what the tags of one struct field say.
type fieldInfo struct {
	field    reflect.StructField
	name     string
	inline   bool
	envVar   string
	required string
	secret   bool
	def      string
	hasDef   bool
}

func fieldsOf(t reflect.Type) []fieldInfo {
	var out []fieldInfo
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() && !f.Anonymous {
			continue
		}
		name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "-" {
			continue
		}
		fi := fieldInfo{field: f, name: name}
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if (f.Anonymous && name == "" || slices.Contains(strings.Split(opts, ","), "inline")) && isStructNode(ft) {
			fi.inline = true
		} else if !f.IsExported() {
			continue
		}
		if fi.name == "" {
			fi.name = snakeCase(f.Name)
		}
		fi.envVar = f.Tag.Get("env")
		fi.required = f.Tag.Get("required")
		fi.secret = f.Tag.Get("secret") == "true"
		fi.def, fi.hasDef = f.Tag.Lookup("default")
		out = append(out, fi)
	}
	return out
}

// isStructNode: a struct decoded field by field (not through UnmarshalText).
func isStructNode(t reflect.Type) bool {
	return t.Kind() == reflect.Struct && !isText(t)
}

func derefType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

func isText(t reflect.Type) bool {
	return reflect.PointerTo(t).Implements(textUnmarshalerType)
}

func snakeCase(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(rs[i-1]) || i+1 < len(rs) && unicode.IsLower(rs[i+1]) && unicode.IsUpper(rs[i-1])) {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// envVarName turns a dotted path into an environment variable name.
func envVarName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r - 'a' + 'A'
		}
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, s)
}

func (d *decoder) envNames(fi fieldInfo, path string) []string {
	var names []string
	if fi.envVar != "" {
		names = append(names, fi.envVar)
	}
	if d.o.envPrefix != "" {
		names = append(names, envVarName(d.o.envPrefix+"_"+path))
	}
	return names
}

// decodeStruct fills v from node. parentSecret is true below a field that
// is secret by tag or by name, so everything under it is masked too.
func (d *decoder) decodeStruct(v reflect.Value, node map[string]any, path, treePath string, parentSecret bool) {
	for _, fi := range fieldsOf(v.Type()) {
		fv := v.FieldByIndex(fi.field.Index)
		secret := parentSecret || fi.secret
		if fi.inline {
			if fv.Kind() == reflect.Pointer {
				d.decodePtrStruct(fv, node, true, path, treePath, secret)
				continue
			}
			d.decodeStruct(fv, node, path, treePath, secret)
			continue
		}
		secret = secret || IsSensitiveName(fi.name) || IsSensitiveName(fi.field.Name)
		p := joinPath(path, fi.name)
		key, raw, found := child(node, fi.name)
		if !found {
			key = fi.name
		}
		tp := joinPath(treePath, key)
		ft := fi.field.Type
		switch {
		case isStructNode(ft):
			sub, _ := d.subMap(raw, p, tp)
			d.decodeStruct(fv, sub, p, tp, secret)
		case ft.Kind() == reflect.Pointer && isStructNode(ft.Elem()):
			sub, ok := d.subMap(raw, p, tp)
			d.decodePtrStruct(fv, sub, ok, p, tp, secret)
		default:
			d.decodeLeaf(fv, fi, raw, found && raw != nil, p, tp, secret)
		}
	}
}

// subMap returns raw as a mapping; ok is false when raw is absent or is not
// one (the latter is an issue).
func (d *decoder) subMap(raw any, path, treePath string) (map[string]any, bool) {
	if raw == nil {
		return nil, false
	}
	m, ok := raw.(map[string]any)
	if !ok {
		o, _ := d.src.tree.originOf(treePath)
		d.issues = append(d.issues, &FieldError{Path: path, Source: o.source, Err: fmt.Errorf("expected a mapping, got %s", kindOf(raw))})
	}
	return m, ok
}

func (d *decoder) decodePtrStruct(fv reflect.Value, node map[string]any, present bool, path, treePath string, parentSecret bool) {
	entries, issues, touched := len(d.entries), len(d.issues), d.touched
	d.touched = false
	nv := reflect.New(fv.Type().Elem())
	d.decodeStruct(nv.Elem(), node, path, treePath, parentSecret)
	if d.touched || present {
		fv.Set(nv)
	} else {
		d.entries, d.issues = d.entries[:entries], d.issues[:issues]
	}
	d.touched = d.touched || touched
}

// decodeLeaf sets one leaf field. secret is true when the field or one of
// its parents is secret by tag or by name.
func (d *decoder) decodeLeaf(fv reflect.Value, fi fieldInfo, raw any, found bool, path, treePath string, secret bool) {
	names := d.envNames(fi, path)
	var (
		chosen   origin
		strVal   string
		useStr   bool
		envVar   string
		have     bool
		fromTree bool
	)
	if found {
		chosen, _ = d.src.tree.originOf(treePath)
		if chosen.source == "" {
			chosen = origin{source: "yaml", rank: rankYAML}
		}
		have, fromTree = true, true
	}
	if o, v, n, ok := d.src.envOverride(names, chosen, have); ok {
		chosen, strVal, useStr, envVar, have, fromTree = o, v, true, n, true, false
	}
	isDefault := false
	if !have && fi.hasDef {
		chosen, strVal, useStr, isDefault, have = origin{source: "default"}, fi.def, true, true, true
	}
	if envVar == "" && len(names) > 0 {
		envVar = names[0]
	}

	secret = secret || chosen.secret || holdsSecret(fv.Type())
	var err error
	switch {
	case fromTree:
		err = assignValue(fv, raw, secret)
	case useStr:
		err = assignString(fv, strVal)
	}
	if err != nil {
		d.issues = append(d.issues, &FieldError{Path: path, EnvVar: envVar, Source: chosen.source, Err: sanitizeErr(err, fv.Type(), secret)})
	}
	if have && !isDefault {
		d.touched = true
	}

	e := Entry{Path: path, EnvVar: envVar, Source: chosen.source, Secret: secret, Required: fi.required, IsDefault: isDefault}
	if have {
		e.Value = maskIf(displayValue(fv), secret)
	}
	d.entries = append(d.entries, e)

	need, terr := requiredIn(fi.required, d.src.env)
	if terr != nil {
		d.issues = append(d.issues, &FieldError{Path: path, EnvVar: envVar, Err: terr})
	}
	if need && fv.IsZero() {
		d.issues = append(d.issues, &FieldError{Path: path, EnvVar: envVar, Source: chosen.source, Err: ErrRequired})
	}
}

// requiredIn reports whether a field tagged required:"tag" must be set in
// env.
func requiredIn(tag, env string) (bool, error) {
	switch tag {
	case "", "false":
		return false, nil
	case "always", "true":
		return true, nil
	case "prod":
		return env == "production" || env == "prod", nil
	case "nondev":
		return env != "development" && env != "dev" && env != "test", nil
	}
	return false, fmt.Errorf("invalid required tag %q (want always, true, prod, or nondev)", tag)
}

func holdsSecret(t reflect.Type) bool {
	for {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
			continue
		}
		return t == secretType
	}
}

func kindOf(v any) string {
	switch v.(type) {
	case map[string]any:
		return "a mapping"
	case []any:
		return "a list"
	}
	return "a scalar"
}

func scalarString(raw any) (string, error) {
	switch x := raw.(type) {
	case nil:
		return "", nil
	case string:
		return x, nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32), nil
	case map[string]any, []any:
		return "", fmt.Errorf("expected a scalar, got %s", kindOf(raw))
	}
	return fmt.Sprint(raw), nil
}

// assignValue sets fv from merged YAML-shaped data. secret marks a value
// under a secret field, so errors from struct children never carry raw text.
func assignValue(fv reflect.Value, raw any, secret bool) error {
	t := fv.Type()
	if t.Kind() == reflect.Pointer {
		if raw == nil {
			return nil
		}
		nv := reflect.New(t.Elem())
		if err := assignValue(nv.Elem(), raw, secret); err != nil {
			return err
		}
		fv.Set(nv)
		return nil
	}
	if isText(t) || t == durationType || isScalarKind(t.Kind()) {
		s, err := scalarString(raw)
		if err != nil {
			return err
		}
		return assignString(fv, s)
	}
	switch t.Kind() {
	case reflect.Slice:
		switch x := raw.(type) {
		case []any:
			out := reflect.MakeSlice(t, len(x), len(x))
			for i, e := range x {
				if err := assignValue(out.Index(i), e, secret); err != nil {
					return fmt.Errorf("[%d]: %w", i, err)
				}
			}
			fv.Set(out)
			return nil
		case map[string]any:
			return fmt.Errorf("expected a list, got a mapping")
		}
		s, err := scalarString(raw)
		if err != nil {
			return err
		}
		return assignString(fv, s)
	case reflect.Map:
		m, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("expected a mapping, got %s", kindOf(raw))
		}
		if t.Key().Kind() != reflect.String {
			return fmt.Errorf("unsupported map key type %s", t.Key())
		}
		out := reflect.MakeMapWithSize(t, len(m))
		keys := mapKeys(m)
		slices.Sort(keys)
		for _, k := range keys {
			ev := reflect.New(t.Elem()).Elem()
			if err := assignValue(ev, m[k], secret); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			out.SetMapIndex(reflect.ValueOf(k).Convert(t.Key()), ev)
		}
		fv.Set(out)
		return nil
	case reflect.Struct:
		m, ok := raw.(map[string]any)
		if !ok && raw != nil {
			return fmt.Errorf("expected a mapping, got %s", kindOf(raw))
		}
		return assignStruct(fv, m, secret)
	case reflect.Interface:
		if raw != nil {
			fv.Set(reflect.ValueOf(raw))
		}
		return nil
	}
	return fmt.Errorf("unsupported type %s", t)
}

// assignStruct fills a struct inside a list or map: YAML and defaults only.
// A child that is secret by tag, type, or name (or under a secret parent)
// reports parse errors without its value.
func assignStruct(v reflect.Value, m map[string]any, parentSecret bool) error {
	var errs []error
	for _, fi := range fieldsOf(v.Type()) {
		fv := v.FieldByIndex(fi.field.Index)
		if fi.inline {
			if fv.Kind() == reflect.Pointer {
				fv.Set(reflect.New(fv.Type().Elem()))
				fv = fv.Elem()
			}
			if err := assignStruct(fv, m, parentSecret || fi.secret); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		secret := parentSecret || fi.secret || holdsSecret(fi.field.Type) ||
			IsSensitiveName(fi.name) || IsSensitiveName(fi.field.Name)
		_, raw, found := child(m, fi.name)
		var err error
		switch {
		case found && raw != nil:
			err = assignValue(fv, raw, secret)
		case fi.hasDef:
			err = assignString(fv, fi.def)
		}
		if err != nil && secret && !isStructNode(derefType(fi.field.Type)) {
			err = sanitizeErr(err, fi.field.Type, true)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", fi.name, err))
		}
	}
	return errors.Join(errs...)
}

func isScalarKind(k reflect.Kind) bool {
	switch k {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// assignString sets fv from text: an environment variable or default tag.
// Slices take comma-separated values.
func assignString(fv reflect.Value, s string) error {
	t := fv.Type()
	if t.Kind() == reflect.Pointer {
		nv := reflect.New(t.Elem())
		if err := assignString(nv.Elem(), s); err != nil {
			return err
		}
		fv.Set(nv)
		return nil
	}
	if isText(t) {
		return fv.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(s))
	}
	if t == durationType {
		v, err := ParseDuration(s)
		if err != nil {
			return err
		}
		fv.SetInt(int64(v))
		return nil
	}
	switch t.Kind() {
	case reflect.String:
		fv.SetString(s)
	case reflect.Bool:
		v, err := strconv.ParseBool(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("invalid boolean %q", s)
		}
		fv.SetBool(v)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v, err := strconv.ParseInt(strings.TrimSpace(s), 10, t.Bits())
		if err != nil {
			return fmt.Errorf("invalid integer %q", s)
		}
		fv.SetInt(v)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v, err := strconv.ParseUint(strings.TrimSpace(s), 10, t.Bits())
		if err != nil {
			return fmt.Errorf("invalid unsigned integer %q", s)
		}
		fv.SetUint(v)
	case reflect.Float32, reflect.Float64:
		v, err := strconv.ParseFloat(strings.TrimSpace(s), t.Bits())
		if err != nil {
			return fmt.Errorf("invalid number %q", s)
		}
		fv.SetFloat(v)
	case reflect.Slice:
		if strings.TrimSpace(s) == "" {
			fv.Set(reflect.MakeSlice(t, 0, 0))
			return nil
		}
		parts := strings.Split(s, ",")
		out := reflect.MakeSlice(t, len(parts), len(parts))
		for i, p := range parts {
			if err := assignString(out.Index(i), strings.TrimSpace(p)); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
		fv.Set(out)
	default:
		return fmt.Errorf("cannot set %s from text", t)
	}
	return nil
}

// displayValue is the report form of a decoded value. URLs show their
// password masked, and so does every nested field or map key that looks
// secret, so the report never holds a raw secret.
func displayValue(v reflect.Value) string {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	switch {
	case v.Type() == urlType:
		return v.Interface().(URL).Redacted()
	case v.Type() == durationType:
		return time.Duration(v.Int()).String()
	}
	if m, ok := v.Interface().(encoding.TextMarshaler); ok {
		b, err := m.MarshalText()
		if err != nil {
			return ""
		}
		return redactURLs(string(b))
	}
	switch v.Kind() {
	case reflect.Slice, reflect.Array:
		parts := make([]string, v.Len())
		for i := range parts {
			parts[i] = displayValue(v.Index(i))
		}
		return strings.Join(parts, ",")
	case reflect.Map:
		parts := make([]string, 0, v.Len())
		for it := v.MapRange(); it.Next(); {
			k := fmt.Sprint(it.Key().Interface())
			parts = append(parts, k+"="+maskIf(displayValue(it.Value()), IsSensitiveName(k)))
		}
		slices.Sort(parts)
		return "{" + strings.Join(parts, ",") + "}"
	case reflect.Struct:
		var parts []string
		for _, fi := range fieldsOf(v.Type()) {
			fv := v.FieldByIndex(fi.field.Index)
			mask := fi.secret || holdsSecret(fi.field.Type) || IsSensitiveName(fi.name) || IsSensitiveName(fi.field.Name)
			parts = append(parts, fi.name+"="+maskIf(displayValue(fv), mask))
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	return redactURLs(fmt.Sprint(v.Interface()))
}

// sanitizeErr keeps a parse error from carrying a raw value into a
// FieldError: a secret field's error names only the type it wanted, and
// any other error has its URL passwords masked.
func sanitizeErr(err error, t reflect.Type, secret bool) error {
	if secret {
		return fmt.Errorf("invalid value for %s (value hidden: the field is secret)", t)
	}
	if s, changed := RedactURLPassword(err.Error()); changed {
		return errors.New(s)
	}
	return err
}

func maskIf(s string, mask bool) string {
	if mask && s != "" {
		return redacted
	}
	return s
}
