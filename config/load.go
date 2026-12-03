package config

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Validator is called on the root struct and on every nested struct
// (including non-nil pointers and list or map elements) after loading.
type Validator interface {
	Validate() error
}

// Load fills a T, which must be a struct type, from every layer.
func Load[T any](opts ...Option) (T, error) {
	v, _, err := LoadWithReport[T](opts...)
	return v, err
}

// LoadWithReport is Load plus the provenance report. On error the value
// is filled as far as possible and the report is still returned, so a
// tool can show what was loaded.
func LoadWithReport[T any](opts ...Option) (T, *Report, error) {
	var out T
	rv := reflect.ValueOf(&out).Elem()
	if rv.Kind() != reflect.Struct {
		return out, nil, fmt.Errorf("config: Load needs a struct type, got %s", rv.Type())
	}
	o := buildOptions(opts)
	src := gather(o)
	d := &decoder{o: o, src: src}
	d.decodeStruct(rv, src.tree.root, "", "", false)
	validate(rv, "", d)

	slices.SortStableFunc(d.entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	rep := &Report{Env: src.env, LoadedFiles: src.files, Entries: d.entries}
	if issues := append(src.issues, d.issues...); len(issues) > 0 {
		return out, rep, &ValidationError{Errors: issues}
	}
	return out, rep, nil
}

func validate(v reflect.Value, path string, d *decoder) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			validate(v.Elem(), path, d)
		}
		return
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			validate(v.Index(i), fmt.Sprintf("%s[%d]", path, i), d)
		}
		return
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			e := reflect.New(it.Value().Type()).Elem()
			e.Set(it.Value())
			validate(e, joinPath(path, fmt.Sprint(it.Key().Interface())), d)
		}
		return
	case reflect.Struct:
	default:
		return
	}
	if isText(v.Type()) {
		return
	}
	for _, fi := range fieldsOf(v.Type()) {
		p := path
		if !fi.inline {
			p = joinPath(path, fi.name)
		}
		validate(v.FieldByIndex(fi.field.Index), p, d)
	}
	var val Validator
	if v.CanAddr() {
		val, _ = v.Addr().Interface().(Validator)
	} else {
		val, _ = v.Interface().(Validator)
	}
	if val != nil {
		if err := val.Validate(); err != nil {
			d.issues = append(d.issues, &FieldError{Path: path, Source: "validate", Err: err})
		}
	}
}

// FieldSpec describes one leaf field of a config struct.
type FieldSpec struct {
	Path     string `json:"path"`
	EnvVar   string `json:"env_var,omitempty"`
	Type     string `json:"type"`
	Default  string `json:"default,omitempty"`
	Required string `json:"required,omitempty"`
	Secret   bool   `json:"secret"`
}

// Describe lists the leaf fields of T in path order, for tools such as an
// env-example generator. Only WithEnvPrefix matters among the options.
// The secret flag here covers the tag, the Secret type, and the name
// heuristic; values from credentials are secret too, but only a load
// knows where values come from.
func Describe[T any](opts ...Option) []FieldSpec {
	o := buildOptions(opts)
	d := &decoder{o: o}
	var out []FieldSpec
	t := reflect.TypeFor[T]()
	if t.Kind() == reflect.Struct {
		d.describe(t, "", &out, map[reflect.Type]bool{}, false)
	}
	slices.SortStableFunc(out, func(a, b FieldSpec) int { return strings.Compare(a.Path, b.Path) })
	return out
}

func (d *decoder) describe(t reflect.Type, path string, out *[]FieldSpec, seen map[reflect.Type]bool, parentSecret bool) {
	if seen[t] {
		return
	}
	seen[t] = true
	defer delete(seen, t)
	for _, fi := range fieldsOf(t) {
		ft := fi.field.Type
		if ft.Kind() == reflect.Pointer && isStructNode(ft.Elem()) {
			ft = ft.Elem()
		}
		secret := parentSecret || fi.secret
		if fi.inline {
			d.describe(ft, path, out, seen, secret)
			continue
		}
		secret = secret || IsSensitiveName(fi.name) || IsSensitiveName(fi.field.Name)
		p := joinPath(path, fi.name)
		if isStructNode(ft) {
			d.describe(ft, p, out, seen, secret)
			continue
		}
		spec := FieldSpec{
			Path:     p,
			Type:     fi.field.Type.String(),
			Default:  fi.def,
			Required: fi.required,
			Secret:   secret || holdsSecret(fi.field.Type),
		}
		if names := d.envNames(fi, p); len(names) > 0 {
			spec.EnvVar = names[0]
		}
		*out = append(*out, spec)
	}
}
