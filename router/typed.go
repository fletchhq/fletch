package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
)

const maxBodyBytes = 1 << 20

// Input is the request type of a typed route. Authorize runs after binding
// and before the handler; a non-nil error stops the request. Implement it on
// the value receiver.
type Input interface {
	Authorize(ctx context.Context) error
}

// Public is embedded in an input type to say, on purpose, that any caller may
// use the route.
type Public struct{}

// Authorize always returns nil.
func (Public) Authorize(context.Context) error { return nil }

// StatusError carries the HTTP status a typed route should answer with. A
// handler or Authorize returns it to pick the status; any other error becomes
// 500 (403 from Authorize).
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string { return e.Message }

// GetJSON registers a typed GET route. Fields of In tagged path:"name" and
// query:"name" are bound from the URL; Out is encoded as the JSON response.
func GetJSON[In Input, Out any](r *Router, pattern string, fn func(*Ctx, *In) (Out, error), opts ...RouteOption) {
	addJSON(r, http.MethodGet, pattern, false, fn, opts)
}

// PostJSON is GetJSON for POST, and also decodes the request body as JSON into
// In. Path and query values override body fields of the same struct.
func PostJSON[In Input, Out any](r *Router, pattern string, fn func(*Ctx, *In) (Out, error), opts ...RouteOption) {
	addJSON(r, http.MethodPost, pattern, true, fn, opts)
}

func addJSON[In Input, Out any](r *Router, method, pattern string, body bool, fn func(*Ctx, *In) (Out, error), opts []RouteOption) {
	full := r.prefix + pattern
	names, err := parsePattern(full)
	if err != nil {
		panic("router: " + err.Error())
	}
	inType := reflect.TypeFor[In]()
	b, err := newBinder(inType, names)
	if err != nil {
		panic(fmt.Sprintf("router: %s %s: %v", method, full, err))
	}
	typed := func(c *Ctx) {
		in := new(In)
		if err := b.bind(c, in, reflect.ValueOf(in).Elem(), body); err != nil {
			c.Error(http.StatusBadRequest, err.Error())
			return
		}
		if err := (*in).Authorize(c.Context()); err != nil {
			writeErr(c, err, http.StatusForbidden, "forbidden")
			return
		}
		out, err := fn(c, in)
		if err != nil {
			writeErr(c, err, http.StatusInternalServerError, "internal server error")
			return
		}
		if err := c.JSON(http.StatusOK, out); err != nil {
			c.Error(http.StatusInternalServerError, "internal server error")
		}
	}
	r.add(&route{
		typed: typed,
		info: RouteInfo{
			Method:     method,
			InputType:  inType.String(),
			OutputType: reflect.TypeFor[Out]().String(),
		},
	}, pattern, opts)
}

func writeErr(c *Ctx, err error, status int, msg string) {
	var se *StatusError
	if errors.As(err, &se) {
		c.Error(se.Status, se.Message)
		return
	}
	c.Error(status, msg)
}

type fieldBind struct {
	name  string
	index []int
}

type binder struct {
	path  []fieldBind
	query []fieldBind
}

func newBinder(t reflect.Type, pathNames []string) (*binder, error) {
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("input type %s must be a struct", t)
	}
	b := &binder{}
	for _, f := range reflect.VisibleFields(t) {
		if !f.IsExported() {
			continue
		}
		if name, ok := f.Tag.Lookup("path"); ok {
			if !contains(pathNames, name) {
				return nil, fmt.Errorf("field %s has path:%q but the pattern has no {%s}", f.Name, name, name)
			}
			if !scalarKind(f.Type.Kind()) {
				return nil, fmt.Errorf("field %s: unsupported path type %s", f.Name, f.Type)
			}
			b.path = append(b.path, fieldBind{name, f.Index})
		}
		if name, ok := f.Tag.Lookup("query"); ok {
			k := f.Type.Kind()
			if k == reflect.Slice {
				k = f.Type.Elem().Kind()
			}
			if !scalarKind(k) {
				return nil, fmt.Errorf("field %s: unsupported query type %s", f.Name, f.Type)
			}
			b.query = append(b.query, fieldBind{name, f.Index})
		}
	}
	return b, nil
}

func (b *binder) bind(c *Ctx, in any, v reflect.Value, body bool) error {
	req := c.Request()
	if body && req.Body != nil && req.Body != http.NoBody {
		dec := json.NewDecoder(http.MaxBytesReader(c.ResponseWriter(), req.Body, maxBodyBytes))
		if err := dec.Decode(in); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("invalid JSON body: %v", err)
		} else if err == nil {
			if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
				return errors.New("invalid JSON body: unexpected trailing data")
			}
		}
	}
	for _, f := range b.path {
		if err := setScalar(v.FieldByIndex(f.index), c.Param(f.name)); err != nil {
			return fmt.Errorf("path parameter %q: %v", f.name, err)
		}
	}
	if len(b.query) == 0 {
		return nil
	}
	q := req.URL.Query()
	for _, f := range b.query {
		vals, ok := q[f.name]
		if !ok {
			continue
		}
		field := v.FieldByIndex(f.index)
		if field.Kind() == reflect.Slice {
			s := reflect.MakeSlice(field.Type(), len(vals), len(vals))
			for i, raw := range vals {
				if err := setScalar(s.Index(i), raw); err != nil {
					return fmt.Errorf("query parameter %q: %v", f.name, err)
				}
			}
			field.Set(s)
			continue
		}
		if err := setScalar(field, vals[0]); err != nil {
			return fmt.Errorf("query parameter %q: %v", f.name, err)
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func scalarKind(k reflect.Kind) bool {
	switch k {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

func setScalar(v reflect.Value, s string) error {
	switch k := v.Kind(); k {
	case reflect.String:
		v.SetString(s)
	case reflect.Bool:
		x, err := strconv.ParseBool(s)
		if err != nil {
			return err
		}
		v.SetBool(x)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		x, err := strconv.ParseInt(s, 10, v.Type().Bits())
		if err != nil {
			return err
		}
		v.SetInt(x)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		x, err := strconv.ParseUint(s, 10, v.Type().Bits())
		if err != nil {
			return err
		}
		v.SetUint(x)
	case reflect.Float32, reflect.Float64:
		x, err := strconv.ParseFloat(s, v.Type().Bits())
		if err != nil {
			return err
		}
		v.SetFloat(x)
	default:
		return fmt.Errorf("unsupported type %s", v.Type())
	}
	return nil
}
