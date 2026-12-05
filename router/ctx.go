package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"unsafe"
)

const maxParams = 8

const maxMultipartMemory = 32 << 20

type param struct {
	name  string
	value string
}

// Ctx wraps the response writer and request for one routed call. It comes
// from a pool and goes back when the handler returns, so a handler must not
// keep it, or anything borrowed from it, past that point. Builds with the
// fletchdebug tag panic when a released Ctx is used.
type Ctx struct {
	w       http.ResponseWriter
	r       *http.Request
	fx      FastExchange
	fctx    context.Context
	fscope  FastScope
	flazy   LazyFastScope
	params  [maxParams]param
	nparams int
	query   url.Values

	collectBind bool
	bindErrs    []*BindError
	st          *state
	pattern     string
	host        string
	hostPattern string
	debugState
}

// Param returns the value captured for the {name} segment, or "" if the
// route has no such parameter.
func (c *Ctx) Param(name string) string {
	c.check()
	for i := 0; i < c.nparams; i++ {
		if c.params[i].name == name {
			return c.params[i].value
		}
	}
	return ""
}

// ParamBytes is Param without the string conversion. The slice aliases the
// request path: callers must treat it as read-only.
func (c *Ctx) ParamBytes(name string) []byte {
	v := c.Param(name)
	if v == "" {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(v), len(v))
}

// Context returns the request context.
func (c *Ctx) Context() context.Context {
	c.check()
	if c.r == nil && c.fx != nil {
		return c.fastContext()
	}
	return c.r.Context()
}

// fastContext is the request context on ServeFast: the scope's, built on
// first use for a LazyFastScope, or the exchange's own with no scope.
func (c *Ctx) fastContext() context.Context {
	if c.fctx == nil {
		if c.flazy != nil {
			c.fctx = c.flazy.Context(c.fx)
		} else {
			c.fctx = exchangeContext(c.fx)
		}
	}
	return c.fctx
}

// exchangeContext is the request context of a ServeFast exchange with no
// scope: the exchange's own, which can end when the client goes away, if it
// has one.
func exchangeContext(x FastExchange) context.Context {
	if cx, ok := x.(interface{ Context() context.Context }); ok {
		return cx.Context()
	}
	return context.Background()
}

// Request returns the current request. On ServeFast it is built on first
// call.
func (c *Ctx) Request() *http.Request {
	c.check()
	return c.req()
}

// ResponseWriter returns the current response writer. On ServeFast it is
// built on first call and shares the response with the fast writes.
func (c *Ctx) ResponseWriter() http.ResponseWriter {
	c.check()
	return c.rw()
}

func (c *Ctx) req() *http.Request {
	if c.r == nil && c.fx != nil {
		r := c.fx.Request()
		if c.fscope != nil {
			r = r.WithContext(c.fastContext())
		}
		c.r = r
	}
	return c.r
}

func (c *Ctx) rw() http.ResponseWriter {
	if c.w == nil && c.fx != nil {
		w := c.fx.ResponseWriter()
		if c.fscope != nil {
			w = c.fscope.ResponseWriter(c.fastContext(), w)
		}
		c.w = w
	}
	return c.w
}

// bodyAppender is a FastExchange that lets a response body be appended in
// place, as httpengine.Context does: straight into the connection's output
// when it can. StartBody returns the buffer to append to; EndBody takes it
// back with the body, and AbortBody leaves the response as it was.
type bodyAppender interface {
	StartBody(status int, contentType string) []byte
	EndBody(body []byte)
	AbortBody()
}

// send writes a complete response body with its Content-Type and status.
func (c *Ctx) send(status int, contentType string, b []byte) error {
	if c.w == nil && c.fx != nil {
		if ba, ok := c.fx.(bodyAppender); ok {
			ba.EndBody(append(ba.StartBody(status, contentType), b...))
			return nil
		}
		c.fx.SetContentType(contentType)
		c.fx.SetStatus(status)
		_, err := c.fx.Write(b)
		return err
	}
	c.w.Header().Set("Content-Type", contentType)
	c.w.WriteHeader(status)
	_, err := c.w.Write(b)
	return err
}

// JSON encodes v and writes it with the given status. Nothing is written
// when encoding fails.
func (c *Ctx) JSON(status int, v any) error {
	c.check()
	if c.w == nil && c.fx != nil {
		if ba, ok := c.fx.(bodyAppender); ok {
			b, err := appendJSONValue(ba.StartBody(status, "application/json"), v)
			if err != nil {
				ba.AbortBody()
				return err
			}
			ba.EndBody(b)
			return nil
		}
	}
	e, b, err := encodeJSON(v)
	if err != nil {
		return err
	}
	err = c.send(status, "application/json", b)
	e.release()
	return err
}

// report hands a server-side error to the router's error reporter, if any.
func (c *Ctx) report(err error) { c.reportStatus(err, http.StatusInternalServerError) }

func (c *Ctx) reportStatus(err error, status int) {
	if err == nil || c.st == nil || c.st.errReporter == nil {
		return
	}
	defer func() { _ = recover() }()
	c.st.errReporter(context.WithValue(c.Context(), reportedStatusKey{}, status), err)
}

type reportedStatusKey struct{}

// ReportedStatus returns the HTTP status the router answered with for the
// error a WithErrorReporter function received, or 0 when ctx is not one the
// router passed.
func ReportedStatus(ctx context.Context) int {
	s, _ := ctx.Value(reportedStatusKey{}).(int)
	return s
}

type errorBody struct {
	Error string `json:"error"`
}

// Error writes {"error": msg} with the given status.
func (c *Ctx) Error(status int, msg string) {
	_ = c.JSON(status, errorBody{Error: msg})
}

// Query returns the first value of the URL query parameter name and
// whether it was present. The query is parsed once per request.
func (c *Ctx) Query(name string) (string, bool) {
	if c.query == nil && c.r == nil && c.fx != nil {
		if v, ok, plain := lookupPlainQuery(c.fx.RawQuery(), name); plain {
			return v, ok
		}
	}
	v := c.QueryAll(name)
	if len(v) == 0 {
		return "", false
	}
	return v[0], true
}

// QueryAll returns every value of the URL query parameter name.
func (c *Ctx) QueryAll(name string) []string {
	c.check()
	if c.query == nil {
		if c.r == nil && c.fx != nil {
			c.query, _ = url.ParseQuery(c.fx.RawQuery())
		} else {
			c.query = c.r.URL.Query()
		}
	}
	return c.query[name]
}

// lookupPlainQuery finds name in a query that needs no decoding, without
// building url.Values; the value is a substring of raw. plain is false
// when raw has escapes or separators url.ParseQuery treats specially, and
// the caller must parse it.
func lookupPlainQuery(raw, name string) (value string, ok, plain bool) {
	if strings.ContainsAny(raw, "%+;") {
		return "", false, false
	}
	for raw != "" {
		var pair string
		pair, raw, _ = strings.Cut(raw, "&")
		key, v, _ := strings.Cut(pair, "=")
		if key == name && pair != "" {
			return v, true, true
		}
	}
	return "", false, true
}

// ParseForm parses a urlencoded or multipart request body, at most 1 MiB.
// It is safe to call more than once.
func (c *Ctx) ParseForm() error {
	return c.ParseFormLimit(maxBodyBytes)
}

// ParseFormLimit is ParseForm with a body limit of maxBytes, for uploads
// larger than 1 MiB; a limit of zero or less is the default 1 MiB.
// Multipart files past 32 MiB spill to temporary files. Call it in a Bind
// method before BindStruct, which then reuses the parsed form.
func (c *Ctx) ParseFormLimit(maxBytes int64) error {
	c.check()
	if maxBytes <= 0 {
		maxBytes = maxBodyBytes
	}
	c.req()
	c.rw()
	if c.r.PostForm != nil {
		return nil
	}
	if c.r.Body != nil {
		c.r.Body = http.MaxBytesReader(c.w, c.r.Body, maxBytes)
	}
	ct, _, _ := mime.ParseMediaType(c.r.Header.Get("Content-Type"))
	if ct == "multipart/form-data" {
		return c.r.ParseMultipartForm(min(maxBytes, maxMultipartMemory))
	}
	if err := c.r.ParseForm(); err != nil {
		return err
	}
	if c.r.Method == http.MethodDelete && ct == "application/x-www-form-urlencoded" {
		return parseDeleteBody(c.r)
	}
	return nil
}

// parseDeleteBody parses a urlencoded DELETE body into r.PostForm and r.Form,
// which net/http does only for POST, PUT and PATCH. Body values come before
// query values in r.Form, as net/http orders them.
func parseDeleteBody(r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	body, err := url.ParseQuery(string(b))
	if err != nil {
		return err
	}
	form := make(url.Values, len(body)+len(r.Form))
	for k, v := range body {
		form[k] = append([]string(nil), v...)
	}
	for k, v := range r.Form {
		form[k] = append(form[k], v...)
	}
	r.PostForm, r.Form = body, form
	return nil
}

// FormValue returns the first body form value of name and whether it was
// present. Call ParseForm first.
func (c *Ctx) FormValue(name string) (string, bool) {
	v := c.FormAll(name)
	if len(v) == 0 {
		return "", false
	}
	return v[0], true
}

// FormAll returns every body form value of name. Call ParseForm first.
func (c *Ctx) FormAll(name string) []string {
	c.check()
	return c.req().PostForm[name]
}

// FormFile returns the first file uploaded as name in a multipart body, or
// nil. Call ParseForm first.
func (c *Ctx) FormFile(name string) *multipart.FileHeader {
	if fs := c.FormFiles(name); len(fs) > 0 {
		return fs[0]
	}
	return nil
}

// FormFiles returns every file uploaded as name in a multipart body. Call
// ParseForm first.
func (c *Ctx) FormFiles(name string) []*multipart.FileHeader {
	c.check()
	if c.req().MultipartForm == nil {
		return nil
	}
	return c.r.MultipartForm.File[name]
}

// DecodeJSON decodes the request body, at most 1 MiB, into v. An empty
// body leaves v unchanged; trailing data after the JSON value is an error.
func (c *Ctx) DecodeJSON(v any) error {
	c.check()
	c.req()
	c.rw()
	if c.r.Body == nil || c.r.Body == http.NoBody {
		return nil
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.w, c.r.Body, maxBodyBytes))
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return &BindError{Msg: "invalid JSON body: " + err.Error()}
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return &BindError{Msg: "invalid JSON body: unexpected trailing data"}
	}
	return nil
}

// Text writes s as text/plain with the given status.
func (c *Ctx) Text(status int, s string) error {
	c.check()
	return c.send(status, "text/plain; charset=utf-8", unsafe.Slice(unsafe.StringData(s), len(s)))
}

func (c *Ctx) hasBindErr(field string) bool {
	for _, e := range c.bindErrs {
		if e.Field == field {
			return true
		}
	}
	return false
}

func (c *Ctx) setPathValues() {
	for i := 0; i < c.nparams; i++ {
		c.r.SetPathValue(c.params[i].name, c.params[i].value)
	}
}
