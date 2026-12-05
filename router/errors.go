package router

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
)

// WithErrorMapper adds a function that picks the status for an error a typed
// route's handler or Authorize returns. It returns 0 when it has no opinion.
// Mappers run in the order they were added, after a *StatusError and before
// the built-in rules: an error with HTTPStatus() int, an error with
// NotFound() bool that reports true (404), and sql.ErrNoRows (404).
func WithErrorMapper(fn func(err error) int) Option {
	return func(s *state) { s.errMappers = append(s.errMappers, fn) }
}

// MapError answers errors that match target by errors.Is with status, such
// as MapError(app.ErrForbidden, http.StatusForbidden).
func MapError(target error, status int) Option {
	return WithErrorMapper(func(err error) int {
		if errors.Is(err, target) {
			return status
		}
		return 0
	})
}

// WithErrorPage sets the page that GetPage and the form routes render for an
// error instead of plain text, and GetHTML for a handler error instead of
// JSON. fn gets the request,
// the chosen status and the original error, which may hold details that must
// not reach the client. A nil Renderer, or one that fails to render, falls
// back to plain text.
func WithErrorPage(fn func(r *http.Request, status int, err error) Renderer) Option {
	return func(s *state) { s.errorPage = fn }
}

// errorStatus picks the status for err, fallback when no rule matches. se is
// set when err is a *StatusError, whose Message may be shown.
func (c *Ctx) errorStatus(err error, fallback int) (status int, se *StatusError) {
	if errors.As(err, &se) {
		return se.Status, se
	}
	if c.st != nil {
		for _, m := range c.st.errMappers {
			if s := m(err); s != 0 {
				return s, nil
			}
		}
	}
	var hs interface{ HTTPStatus() int }
	if errors.As(err, &hs) {
		return hs.HTTPStatus(), nil
	}
	var nf interface{ NotFound() bool }
	if errors.As(err, &nf) && nf.NotFound() || errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound, nil
	}
	return fallback, nil
}

// writeErrorPage renders the configured error page and reports whether it
// wrote the response.
func writeErrorPage(c *Ctx, status int, err error) bool {
	if c.st == nil || c.st.errorPage == nil {
		return false
	}
	page := c.st.errorPage(c.req(), status, err)
	if page == nil {
		return false
	}
	var b strings.Builder
	if rerr := page.Render(c.Context(), &b); rerr != nil {
		c.report(rerr)
		return false
	}
	c.rw().Header().Set("Content-Type", "text/html; charset=utf-8")
	c.rw().WriteHeader(status)
	_, _ = io.WriteString(c.rw(), b.String())
	return true
}
