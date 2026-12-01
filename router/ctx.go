package router

import (
	"context"
	"encoding/json"
	"net/http"
	"unsafe"
)

const maxParams = 8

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
	params  [maxParams]param
	nparams int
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
	return c.r.Context()
}

// Request returns the current request.
func (c *Ctx) Request() *http.Request {
	c.check()
	return c.r
}

// ResponseWriter returns the current response writer.
func (c *Ctx) ResponseWriter() http.ResponseWriter {
	c.check()
	return c.w
}

// JSON encodes v and writes it with the given status. Nothing is written
// when encoding fails.
func (c *Ctx) JSON(status int, v any) error {
	c.check()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.w.Header().Set("Content-Type", "application/json")
	c.w.WriteHeader(status)
	_, err = c.w.Write(b)
	return err
}

type errorBody struct {
	Error string `json:"error"`
}

// Error writes {"error": msg} with the given status.
func (c *Ctx) Error(status int, msg string) {
	_ = c.JSON(status, errorBody{Error: msg})
}

func (c *Ctx) setPathValues() {
	for i := 0; i < c.nparams; i++ {
		c.r.SetPathValue(c.params[i].name, c.params[i].value)
	}
}
