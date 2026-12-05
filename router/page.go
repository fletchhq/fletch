package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
)

// PageResult is the answer of a page or form route: a rendered body, a
// redirect, or both, with a status and extra headers. Status 0 means 200, or
// 303 when Location is set. A nil *PageResult answers 204.
type PageResult struct {
	Status   int
	Header   http.Header
	Body     Renderer
	Location string
}

// Page returns a 200 result that renders body as text/html.
func Page(body Renderer) *PageResult {
	return &PageResult{Body: body}
}

// Redirect returns a result that redirects to url with status, such as
// http.StatusFound.
func Redirect(url string, status int) *PageResult {
	return &PageResult{Status: status, Location: url}
}

// SeeOther redirects to url with 303, the answer to a good form post.
func SeeOther(url string) *PageResult {
	return Redirect(url, http.StatusSeeOther)
}

// WithStatus sets the status and returns p.
func (p *PageResult) WithStatus(status int) *PageResult {
	p.Status = status
	return p
}

// WithHeader adds a response header and returns p. A header set here
// replaces one set earlier by middleware, except Set-Cookie, which is added.
func (p *PageResult) WithHeader(key, value string) *PageResult {
	if p.Header == nil {
		p.Header = http.Header{}
	}
	p.Header.Add(key, value)
	return p
}

// RenderFunc adapts a function to Renderer.
type RenderFunc func(ctx context.Context, w io.Writer) error

// Render calls f.
func (f RenderFunc) Render(ctx context.Context, w io.Writer) error { return f(ctx, w) }

// FormErrors receives the bind errors of a page or form route. Embed it in
// the input type: a request that does not bind then still runs Authorize and
// the handler, which checks Valid and re-renders the form. A result with a
// body, no Location and no Status is answered with 422 while the input is
// not Valid, and every 422 page gets Cache-Control: no-store unless the
// result sets one. BindStruct collects every field error; a generated Bind
// reports its first.
type FormErrors struct {
	errs []*BindError
}

type bindErrorSink interface {
	setBindErrors([]*BindError)
	hasFormErrors() bool
}

func (f *FormErrors) setBindErrors(errs []*BindError) { f.errs = errs }

func (f *FormErrors) hasFormErrors() bool { return len(f.errs) > 0 }

// Valid reports whether there are no errors.
func (f *FormErrors) Valid() bool { return len(f.errs) == 0 }

// Errors returns every error, in binding order.
func (f *FormErrors) Errors() []*BindError { return f.errs }

// FieldError returns the first message for field, or "".
func (f *FormErrors) FieldError(field string) string {
	for _, e := range f.errs {
		if e.Field == field {
			return e.Msg
		}
	}
	return ""
}

// AddError records an error the handler found, such as a taken email, so it
// renders with the binding errors.
func (f *FormErrors) AddError(field, msg string) {
	f.errs = append(f.errs, &BindError{Field: field, Msg: msg})
}

// GetPage registers a typed GET route that answers a PageResult, so a page
// can set its status and headers or redirect. Errors are answered with the
// WithErrorPage page, or as text/plain; the status comes from a StatusError,
// WithErrorMapper and the built-in rules (see WithErrorMapper), else 500.
func GetPage[In any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (*PageResult, error)) {
	addPage(r, http.MethodGet, name, pattern, h)
}

// PostForm registers a typed POST route for an HTML form. The form binds
// like any typed route; embed FormErrors in the input to re-render the form
// on a bind error instead of answering 400. Errors are answered as in
// GetPage.
func PostForm[In any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (*PageResult, error)) {
	addPage(r, http.MethodPost, name, pattern, h)
}

// PutForm is PostForm for PUT.
func PutForm[In any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (*PageResult, error)) {
	addPage(r, http.MethodPut, name, pattern, h)
}

// PatchForm is PostForm for PATCH.
func PatchForm[In any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (*PageResult, error)) {
	addPage(r, http.MethodPatch, name, pattern, h)
}

// DeleteForm is PostForm for DELETE.
func DeleteForm[In any, P interface {
	*In
	Input
}](r *Router, name, pattern string, h func(*Ctx, P) (*PageResult, error)) {
	addPage(r, http.MethodDelete, name, pattern, h)
}

func addPage[In any, P interface {
	*In
	Input
}](r *Router, method, name, pattern string, h func(*Ctx, P) (*PageResult, error)) {
	add(r, method, name, pattern, "html", reflect.TypeFor[*PageResult](), h, true, func(c *Ctx, in P) {
		p, err := h(c, in)
		if err != nil {
			writePageErr(c, err, http.StatusInternalServerError)
			return
		}
		if fe, ok := any(in).(bindErrorSink); ok && p != nil && p.Body != nil && p.Status == 0 && p.Location == "" && fe.hasFormErrors() {
			q := *p
			q.Status = http.StatusUnprocessableEntity
			p = &q
		}
		writePage(c, p)
	})
}

// writePage renders the body into a buffer first, so a render error still
// becomes a clean error response.
func writePage(c *Ctx, p *PageResult) {
	if p == nil {
		c.rw().WriteHeader(http.StatusNoContent)
		return
	}
	b := getBuffer()
	defer putBuffer(b)
	if p.Body != nil {
		if err := p.Body.Render(c.Context(), b); err != nil {
			writePageErr(c, err, http.StatusInternalServerError)
			return
		}
	}
	h := c.rw().Header()
	for k, vs := range p.Header {
		if k == "Set-Cookie" {
			h[k] = append(h[k], vs...)
		} else {
			h[k] = vs
		}
	}
	status := p.Status
	if p.Location != "" {
		h.Set("Location", p.Location)
		if status == 0 {
			status = http.StatusSeeOther
		}
	}
	if status == 0 {
		status = http.StatusOK
	}
	if p.Body != nil && h.Get("Content-Type") == "" {
		h.Set("Content-Type", "text/html; charset=utf-8")
	}
	if status == http.StatusUnprocessableEntity && p.Header.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-store")
	}
	c.rw().WriteHeader(status)
	_, _ = c.rw().Write(b.Bytes())
}

// writePageErr answers err with the error page, or as text/plain. Only a
// StatusError message or a bind error is shown; other errors show the
// status text.
func writePageErr(c *Ctx, err error, fallback int) {
	status, se := c.errorStatus(err, fallback)
	msg := ""
	var be *BindError
	switch {
	case se != nil:
		msg = se.Message
	case errors.As(err, &be):
		msg = be.Error()
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	if status >= 500 {
		c.reportStatus(err, status)
	}
	if writeErrorPage(c, status, err) {
		return
	}
	http.Error(c.rw(), msg, status)
}
