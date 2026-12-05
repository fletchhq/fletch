package router

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Precognition headers, as Laravel Precognition and its client libraries
// send and expect them.
const (
	// HeaderPrecognition marks a request that asks only whether its input
	// would pass validation, and the response to one.
	HeaderPrecognition = "Precognition"
	// HeaderPrecognitionValidateOnly lists, comma-separated, the fields a
	// Precognition request wants validated; errors on other fields are
	// dropped.
	HeaderPrecognitionValidateOnly = "Precognition-Validate-Only"
	// HeaderPrecognitionSuccess is set to "true" on a Precognition response
	// whose input passed.
	HeaderPrecognitionSuccess = "Precognition-Success"
)

// PrecognitionErrors is the 422 body of a Precognition request whose input
// failed: the first message, and every message by field name.
type PrecognitionErrors struct {
	Message string              `json:"message"`
	Errors  map[string][]string `json:"errors"`
}

// IsPrecognition reports whether r carries Precognition: true. A typed
// route answers such a request itself after Bind and Authorize and never
// calls its handler; a plain http.Handler that validates by hand checks
// IsPrecognition and answers with PrecognitionRespond before doing any
// work.
func IsPrecognition(r *http.Request) bool {
	return isPrecognitionValue(r.Header.Get(HeaderPrecognition))
}

// PrecognitionValidateOnly returns the field names of r's
// Precognition-Validate-Only header, or nil when every field is validated.
func PrecognitionValidateOnly(r *http.Request) []string {
	return splitValidateOnly(r.Header.Get(HeaderPrecognitionValidateOnly))
}

// PrecognitionRespond answers the Precognition request r with the outcome
// of errs, after dropping errors on fields its Precognition-Validate-Only
// header does not name (matched exactly or ignoring case): 204 with
// Precognition-Success: true when none are left, else 422 with a
// PrecognitionErrors body. Both carry Precognition: true and
// Vary: Precognition.
func PrecognitionRespond(w http.ResponseWriter, r *http.Request, errs []*BindError) error {
	return writePrecognition(w, PrecognitionValidateOnly(r), errs)
}

func isPrecognitionValue(v string) bool {
	return strings.EqualFold(strings.TrimSpace(v), "true")
}

func splitValidateOnly(raw string) []string {
	if raw == "" {
		return nil
	}
	var fields []string
	for _, f := range strings.Split(raw, ",") {
		if f = strings.TrimSpace(f); f != "" {
			fields = append(fields, f)
		}
	}
	return fields
}

func writePrecognition(w http.ResponseWriter, only []string, errs []*BindError) error {
	setPrecognitionHeaders(w.Header())
	errs = filterPrecognition(errs, only)
	if len(errs) == 0 {
		w.Header().Set(HeaderPrecognitionSuccess, "true")
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	body := PrecognitionErrors{Message: errs[0].Error(), Errors: make(map[string][]string, len(errs))}
	for _, e := range errs {
		body.Errors[e.Field] = append(body.Errors[e.Field], e.Msg)
	}
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_, err = w.Write(b)
	return err
}

// PrecognitionVary adds Vary: Precognition to every response, so a shared
// cache never answers a Precognition request with a full response, or the
// other way round. Use it on routes whose responses are cached; typed
// routes already set it on Precognition responses.
func PrecognitionVary(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addVary(w.Header(), HeaderPrecognition)
		next.ServeHTTP(w, r)
	})
}

func setPrecognitionHeaders(h http.Header) {
	h.Set(HeaderPrecognition, "true")
	addVary(h, HeaderPrecognition)
}

func addVary(h http.Header, name string) {
	for _, v := range h.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(f), name) {
				return
			}
		}
	}
	h.Add("Vary", name)
}

func filterPrecognition(errs []*BindError, only []string) []*BindError {
	if len(only) == 0 {
		return errs
	}
	var kept []*BindError
	for _, e := range errs {
		for _, f := range only {
			if strings.EqualFold(e.Field, f) {
				kept = append(kept, e)
				break
			}
		}
	}
	return kept
}

// requestHeader reads a request header without building an *http.Request.
// On ServeFast it asks the exchange, through a Header(name string) []byte
// method as httpengine.Context has; an exchange without one reads as
// having no such header, so it serves no Precognition request.
func (c *Ctx) requestHeader(name string) string {
	if c.r == nil && c.fx != nil {
		if hr, ok := c.fx.(interface{ Header(string) []byte }); ok {
			return string(hr.Header(name))
		}
		return ""
	}
	return c.r.Header.Get(name)
}

// servePrecognition runs a typed route for a Precognition request: Bind,
// collecting every field error, then Authorize, then the answer. The
// handler never runs. An error that names no field, such as a malformed
// body, is answered as it would be without Precognition.
func servePrecognition(c *Ctx, in Input, page, public bool) {
	setPrecognitionHeaders(c.rw().Header())
	c.collectBind = true
	err := in.Bind(c)
	c.collectBind = false
	errs := c.bindErrs
	if err != nil {
		var be *BindError
		if !errors.As(err, &be) {
			answerBindFailure(c, err, page)
			return
		}
		if len(errs) == 0 {
			errs = []*BindError{be}
		}
	}
	for _, e := range errs {
		if e.Field == "" {
			answerBindFailure(c, e, page)
			return
		}
	}
	if !public {
		if err := in.Authorize(c.Context()); err != nil {
			if page {
				writePageErr(c, err, http.StatusForbidden)
			} else {
				writeErr(c, err, http.StatusForbidden, "forbidden")
			}
			return
		}
	}
	only := splitValidateOnly(c.requestHeader(HeaderPrecognitionValidateOnly))
	if err := writePrecognition(c.rw(), only, errs); err != nil {
		c.report(err)
	}
}

func answerBindFailure(c *Ctx, err error, page bool) {
	if page {
		writePageErr(c, err, http.StatusBadRequest)
		return
	}
	writeBindErr(c, err)
}
