package router

import (
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

type acceptRange struct {
	typ, sub string
	q        float64
	order    int
}

func parseAccept(h string) []acceptRange {
	var out []acceptRange
	for i, part := range strings.Split(h, ",") {
		mt, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		typ, sub, ok := strings.Cut(mt, "/")
		if !ok {
			continue
		}
		q := 1.0
		if v, has := params["q"]; has {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f < 0 || f > 1 {
				continue
			}
			q = f
		}
		out = append(out, acceptRange{typ, sub, q, i})
	}
	return out
}

// quality returns the q value the Accept ranges give to media type mt, using
// the most specific matching range, or -1 when no range matches.
func quality(ranges []acceptRange, mt string) float64 {
	typ, sub, _ := strings.Cut(strings.ToLower(mt), "/")
	best, spec := -1.0, -1
	for _, r := range ranges {
		s := -1
		switch {
		case r.typ == typ && r.sub == sub:
			s = 2
		case r.typ == typ && r.sub == "*":
			s = 1
		case r.typ == "*" && r.sub == "*":
			s = 0
		}
		if s > spec {
			best, spec = r.q, s
		}
	}
	return best
}

// Accepts returns the media type among mediaTypes that the request prefers
// according to its Accept header, honoring q values, wildcards, and the most
// specific range. Ties go to the earlier media type. It returns "" when none
// is acceptable. A request without an Accept header accepts anything, so the
// first media type wins.
func Accepts(r *http.Request, mediaTypes ...string) string {
	if len(mediaTypes) == 0 {
		return ""
	}
	h := strings.Join(r.Header.Values("Accept"), ",")
	if strings.TrimSpace(h) == "" {
		return mediaTypes[0]
	}
	ranges := parseAccept(h)
	type scored struct {
		mt  string
		q   float64
		idx int
	}
	var ok []scored
	for i, mt := range mediaTypes {
		if q := quality(ranges, mt); q > 0 {
			ok = append(ok, scored{mt, q, i})
		}
	}
	if len(ok) == 0 {
		return ""
	}
	sort.SliceStable(ok, func(i, j int) bool { return ok[i].q > ok[j].q })
	return ok[0].mt
}

// Offer is one representation a handler can produce.
type Offer struct {
	MediaType string
	Handler   http.Handler
}

// Negotiate serves the offer the request prefers and sets Vary: Accept. When
// no offer is acceptable it answers 406 Not Acceptable as a Problem.
func Negotiate(w http.ResponseWriter, r *http.Request, offers ...Offer) {
	w.Header().Add("Vary", "Accept")
	types := make([]string, len(offers))
	for i, o := range offers {
		types[i] = o.MediaType
	}
	best := Accepts(r, types...)
	for _, o := range offers {
		if o.MediaType == best && best != "" {
			o.Handler.ServeHTTP(w, r)
			return
		}
	}
	_ = WriteProblem(w, Problem{
		Status: http.StatusNotAcceptable,
		Detail: "no acceptable representation; available: " + strings.Join(types, ", "),
	})
}
