package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync"
)

const maxBodyBytes = 1 << 20

// Input is the request type of a typed route, implemented on the pointer.
// Bind fills the input from the request; router/bindgen generates it from
// struct tags (path, query, form, json, validate), and BindStruct does the
// same by reflection. Authorize runs after Bind and before the handler; a
// non-nil error stops the request.
type Input interface {
	Bind(c *Ctx) error
	Authorize(ctx context.Context) error
}

// Public is embedded in an input type to say, on purpose, that any caller may
// use the route.
type Public struct{}

// Authorize always returns nil.
func (Public) Authorize(context.Context) error { return nil }

// Renderer is a page an HTML route returns. crest.Component satisfies it.
type Renderer interface {
	Render(ctx context.Context, w io.Writer) error
}

// StatusError carries the HTTP status a typed route should answer with. A
// handler or Authorize returns it to pick the status; any other error becomes
// 500 (403 from Authorize). Message is shown to the client; Err is the cause,
// kept for errors.Is and logs.
type StatusError struct {
	Status  int
	Message string
	Err     error
}

func (e *StatusError) Error() string {
	switch {
	case e.Message != "":
		return e.Message
	case e.Err != nil:
		return e.Err.Error()
	}
	return http.StatusText(e.Status)
}

// Unwrap returns Err.
func (e *StatusError) Unwrap() error { return e.Err }

// HTTPStatus returns Status, so packages that cannot import router can
// match the error by interface{ HTTPStatus() int }.
func (e *StatusError) HTTPStatus() int { return e.Status }

// BindError is a request that does not fit its input type: a malformed
// value or a failed validate rule. Typed routes answer it with 400.
type BindError struct {
	Field string
	Msg   string
}

func (e *BindError) Error() string {
	if e.Field == "" {
		return e.Msg
	}
	return e.Field + ": " + e.Msg
}

// GetJSON registers a typed GET route whose result is encoded as JSON. name
// may be "" for an unnamed route.
func GetJSON[In any, Out any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (Out, error)) {
	addJSON(r, http.MethodGet, name, pattern, h)
}

// PostJSON is GetJSON for POST.
func PostJSON[In any, Out any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (Out, error)) {
	addJSON(r, http.MethodPost, name, pattern, h)
}

// PutJSON is GetJSON for PUT.
func PutJSON[In any, Out any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (Out, error)) {
	addJSON(r, http.MethodPut, name, pattern, h)
}

// PatchJSON is GetJSON for PATCH.
func PatchJSON[In any, Out any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (Out, error)) {
	addJSON(r, http.MethodPatch, name, pattern, h)
}

// DeleteJSON is GetJSON for DELETE.
func DeleteJSON[In any, Out any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (Out, error)) {
	addJSON(r, http.MethodDelete, name, pattern, h)
}

// GetText registers a typed GET route that answers text/plain.
func GetText[In any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (string, error)) {
	addText(r, http.MethodGet, name, pattern, h)
}

// PostText is GetText for POST.
func PostText[In any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (string, error)) {
	addText(r, http.MethodPost, name, pattern, h)
}

// GetHTML registers a typed GET route that renders the returned page as
// text/html. The page renders into a buffer first, so a render error still
// becomes a clean 500.
func GetHTML[In any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (Renderer, error)) {
	add(r, http.MethodGet, name, pattern, "html", reflect.TypeFor[Renderer](), h, false, func(c *Ctx, in P) {
		page, err := h(c, in)
		if err != nil {
			if c.st != nil && c.st.errorPage != nil {
				writePageErr(c, err, http.StatusInternalServerError)
			} else {
				writeErr(c, err, http.StatusInternalServerError, "internal server error")
			}
			return
		}
		if err := c.sendPage(page); err != nil {
			c.report(err)
			c.Error(http.StatusInternalServerError, "internal server error")
		}
	})
}

// sendPage renders page as a 200 text/html response. Nothing is written
// when it fails.
func (c *Ctx) sendPage(page Renderer) error {
	const ctype = "text/html; charset=utf-8"
	if c.w == nil && c.fx != nil {
		if ba, ok := c.fx.(bodyAppender); ok {
			w := appendWriterPool.Get().(*appendWriter)
			w.b = ba.StartBody(http.StatusOK, ctype)
			err := c.render(page, w)
			b := w.b
			w.b = nil
			appendWriterPool.Put(w)
			if err != nil {
				ba.AbortBody()
				return err
			}
			ba.EndBody(b)
			return nil
		}
	}
	b := getBuffer()
	defer putBuffer(b)
	if err := c.render(page, b); err != nil {
		return err
	}
	return c.send(http.StatusOK, ctype, b.Bytes())
}

// appendWriter is an io.Writer that appends to b.
type appendWriter struct{ b []byte }

func (w *appendWriter) Write(p []byte) (int, error) {
	w.b = append(w.b, p...)
	return len(p), nil
}

func (w *appendWriter) WriteString(s string) (int, error) {
	w.b = append(w.b, s...)
	return len(s), nil
}

var appendWriterPool = sync.Pool{New: func() any { return new(appendWriter) }}

func addJSON[In any, Out any, P interface {
	*In
	Input
}](r *Router, method, name, pattern string, h func(*Ctx, P) (Out, error)) {
	add(r, method, name, pattern, "json", reflect.TypeFor[Out](), h, false, func(c *Ctx, in P) {
		out, err := h(c, in)
		if err != nil {
			writeErr(c, err, http.StatusInternalServerError, "internal server error")
			return
		}
		if err := c.JSON(http.StatusOK, out); err != nil {
			c.report(err)
			c.Error(http.StatusInternalServerError, "internal server error")
		}
	})
}

func addText[In any, P interface {
	*In
	Input
}](r *Router, method, name, pattern string, h func(*Ctx, P) (string, error)) {
	add(r, method, name, pattern, "text", reflect.TypeFor[string](), h, false, func(c *Ctx, in P) {
		out, err := h(c, in)
		if err != nil {
			writeErr(c, err, http.StatusInternalServerError, "internal server error")
			return
		}
		_ = c.Text(http.StatusOK, out)
	})
}

// add registers a typed route: Bind, then Authorize, then serve. The input
// type is checked against the pattern once, here. A page route answers
// errors as text and hands bind errors to an input that embeds FormErrors.
// A Precognition request stops before serve; see servePrecognition.
func add[In any, P interface {
	*In
	Input
}](r *Router, method, name, pattern, kind string, out reflect.Type, handler any, page bool, serve func(*Ctx, P)) {
	full := r.prefix + pattern
	specs, err := parsePattern(full)
	if err != nil {
		panic("router: " + err.Error())
	}
	inType := reflect.TypeFor[In]()
	if _, err := newBinder(inType, paramNames(specs)); err != nil {
		panic(fmt.Sprintf("router: %s %s: %v", method, full, err))
	}
	public := authorizeIsPublic(inType)
	typed := func(c *Ctx) {
		in := P(new(In))
		if isPrecognitionValue(c.requestHeader(HeaderPrecognition)) {
			servePrecognition(c, in, page, public)
			return
		}
		sink, collect := any(in).(bindErrorSink)
		c.collectBind = page && collect
		if err := in.Bind(c); err != nil {
			var be *BindError
			switch {
			case c.collectBind && errors.As(err, &be):
				errs := c.bindErrs
				if len(errs) == 0 {
					errs = []*BindError{be}
				}
				sink.setBindErrors(errs)
			case page:
				writePageErr(c, err, http.StatusBadRequest)
				return
			default:
				writeBindErr(c, err)
				return
			}
		}
		c.collectBind = false
		if public {
			serve(c, in)
			return
		}
		if err := in.Authorize(c.Context()); err != nil {
			if page {
				writePageErr(c, err, http.StatusForbidden)
			} else {
				writeErr(c, err, http.StatusForbidden, "forbidden")
			}
			return
		}
		serve(c, in)
	}
	opts := []RouteOption{WithName(name)}
	r.add(&route{
		typed: typed,
		info: RouteInfo{
			Method:     method,
			InputType:  inType.String(),
			OutputType: out.String(),
		},
		kind:      kind,
		handler:   funcName(handler),
		authorize: authorizeInfo(inType),
	}, pattern, opts)
}

func writeBindErr(c *Ctx, err error) {
	var be *BindError
	if errors.As(err, &be) {
		_ = c.JSON(http.StatusBadRequest, bindErrorBody{Error: be.Msg, Field: be.Field})
		return
	}
	writeErr(c, err, http.StatusBadRequest, err.Error())
}

type bindErrorBody struct {
	Error string `json:"error"`
	Field string `json:"field,omitempty"`
}

// writeErr answers err as JSON. A StatusError shows its Message, a mapped
// error its status text, and anything else msg.
func writeErr(c *Ctx, err error, fallback int, msg string) {
	status, se := c.errorStatus(err, fallback)
	switch {
	case se != nil:
		msg = se.Message
	case status != fallback:
		msg = strings.ToLower(http.StatusText(status))
	}
	if status >= 500 {
		c.reportStatus(err, status)
	}
	c.Error(status, msg)
}

// unescapeFuncName undoes the linker's escaping of dots in the last
// element of an import path: fletch.page's functions are named
// "fletch%2epage.F" at run time.
func unescapeFuncName(name string) string { return strings.ReplaceAll(name, "%2e", ".") }

func funcName(f any) string {
	v := reflect.ValueOf(f)
	if v.Kind() != reflect.Func || v.IsNil() {
		return ""
	}
	if fn := runtime.FuncForPC(v.Pointer()); fn != nil {
		return unescapeFuncName(fn.Name())
	}
	return ""
}

// authorizeIsPublic reports whether the Authorize method of t is the one
// promoted from an embedded Public, which allows every request, so a typed
// route can skip the call and the request context it would build. The
// method of t is then a compiler-generated wrapper, and Public sits at
// depth one, where any other Authorize would be ambiguous.
func authorizeIsPublic(t reflect.Type) bool {
	embedsPublic := false
	for i := range t.NumField() {
		if f := t.Field(i); f.Anonymous && f.Type == reflect.TypeFor[Public]() {
			embedsPublic = true
		}
	}
	m, ok := t.MethodByName("Authorize")
	if !embedsPublic || !ok {
		return false
	}
	fn := runtime.FuncForPC(m.Func.Pointer())
	if fn == nil {
		return false
	}
	file, _ := fn.FileLine(fn.Entry())
	return file == "<autogenerated>"
}

// authorizeInfo names the Authorize method an input type uses. An input
// that embeds Public is reported as public.
func authorizeInfo(t reflect.Type) *AuthorizeInfo {
	for i := range t.NumField() {
		if f := t.Field(i); f.Anonymous && f.Type == reflect.TypeFor[Public]() {
			return &AuthorizeInfo{Method: "router.Public.Authorize", Public: true}
		}
	}
	pkg := t.PkgPath()
	if i := strings.LastIndexByte(pkg, '/'); i >= 0 {
		pkg = pkg[i+1:]
	}
	if _, ok := t.MethodByName("Authorize"); ok {
		return &AuthorizeInfo{Method: pkg + "." + t.Name() + ".Authorize"}
	}
	return &AuthorizeInfo{Method: pkg + ".(*" + t.Name() + ").Authorize"}
}
