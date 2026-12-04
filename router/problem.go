package router

import (
	"encoding/json"
	"net/http"
)

// ProblemContentType is the media type of an RFC 9457 problem details body.
const ProblemContentType = "application/problem+json"

// Problem is an RFC 9457 problem details object. Extensions are written as
// additional members; an extension named like a standard member is ignored.
type Problem struct {
	// Type is a URI that identifies the problem type. Empty means
	// "about:blank", which is omitted from the output.
	Type string
	// Title is a short, human-readable summary. Empty means the status text.
	Title string
	// Status is the HTTP status code. Zero means 500.
	Status int
	// Detail explains this occurrence of the problem.
	Detail string
	// Instance identifies this occurrence, such as a request ID URI.
	Instance   string
	Extensions map[string]any
}

// NewProblem returns a Problem for status with the given detail.
func NewProblem(status int, detail string) Problem {
	return Problem{Status: status, Detail: detail}
}

func (p Problem) normalized() Problem {
	if p.Status == 0 {
		p.Status = http.StatusInternalServerError
	}
	if p.Title == "" {
		p.Title = http.StatusText(p.Status)
	}
	if p.Type == "about:blank" {
		p.Type = ""
	}
	return p
}

// Error makes a Problem usable as an error.
func (p Problem) Error() string {
	p = p.normalized()
	if p.Detail != "" {
		return p.Title + ": " + p.Detail
	}
	return p.Title
}

// HTTPStatus lets typed routes answer a returned Problem with its status.
func (p Problem) HTTPStatus() int { return p.normalized().Status }

// MarshalJSON writes the standard members, then the extensions.
func (p Problem) MarshalJSON() ([]byte, error) {
	p = p.normalized()
	m := map[string]any{"title": p.Title, "status": p.Status}
	if p.Type != "" {
		m["type"] = p.Type
	}
	if p.Detail != "" {
		m["detail"] = p.Detail
	}
	if p.Instance != "" {
		m["instance"] = p.Instance
	}
	for k, v := range p.Extensions {
		if _, reserved := m[k]; reserved || k == "type" || k == "detail" || k == "instance" {
			continue
		}
		m[k] = v
	}
	return json.Marshal(m)
}

// WriteProblem writes p as application/problem+json with its status. Nothing
// is written when encoding fails.
func WriteProblem(w http.ResponseWriter, p Problem) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", ProblemContentType)
	w.WriteHeader(p.normalized().Status)
	_, err = w.Write(b)
	return err
}

// Problem writes p as application/problem+json with its status.
func (c *Ctx) Problem(p Problem) error {
	c.check()
	return WriteProblem(c.rw(), p)
}
