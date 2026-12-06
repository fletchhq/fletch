package router

import "reflect"

// ValidateStruct runs the validate tag rules that request binding applies
// (required, omitempty, min, max, oneof) on v, a struct or a pointer to one,
// and returns one *BindError per failing field, named as binding names it.
// Fields promoted from embedded structs are checked; named struct fields are
// not descended into. A nil pointer, a nil, or a non-struct has nothing to
// check and returns nil. A field whose validate tag is malformed reports
// that as its error.
func ValidateStruct(v any) []*BindError {
	rv := reflect.ValueOf(v)
	for rv.IsValid() && rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() || rv.Kind() != reflect.Struct {
		return nil
	}
	var errs []*BindError
	for _, f := range boundFields(rv.Type()) {
		tag, ok := f.Tag.Lookup("validate")
		if !ok {
			continue
		}
		rules, err := parseRules(tag, f.Type)
		if err != nil {
			errs = append(errs, &BindError{Field: tagName(f), Msg: err.Error()})
			continue
		}
		fv, ok := readField(rv, f.Index)
		if !ok {
			continue
		}
		if msg := check(fv, rules); msg != "" {
			errs = append(errs, &BindError{Field: tagName(f), Msg: msg})
		}
	}
	return errs
}

func readField(v reflect.Value, index []int) (reflect.Value, bool) {
	for n, i := range index {
		if n > 0 && v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}, false
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v, true
}
