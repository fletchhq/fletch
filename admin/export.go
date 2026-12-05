package admin

import (
	"context"
	"encoding/csv"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
)

// errExportTooBig means an export matches more rows than WithExportLimit.
var errExportTooBig = errors.New("admin: the export matches too many rows")

// csvCell neutralizes a value a spreadsheet would run as a formula: cells
// starting with = + - @ tab or carriage return get a leading apostrophe.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// cellText is a cell as plain text for a CSV export.
func cellText(c cellData) string {
	switch c.Kind {
	case "null":
		return ""
	case "bool":
		if c.True {
			return "Yes"
		}
		return "No"
	case "chips":
		return strings.Join(c.Items, ", ")
	case "kv":
		parts := make([]string, len(c.Pairs))
		for i, p := range c.Pairs {
			parts[i] = p.Key + "=" + p.Value
		}
		return strings.Join(parts, ", ")
	case "image":
		return ""
	}
	return c.Text
}

// export writes the rows of q as CSV: the visible columns of the subject's
// index, without Sensitive fields. It refuses queries above the panel's
// export limit before it writes anything.
func (rt *resRT[T, ID]) export(ctx context.Context, q indexQuery, w io.Writer) (int, error) {
	pr := rt.prepare(ctx, q, indexOpts{})
	var cols []FieldDef[T]
	for _, f := range pr.cols {
		if !f.meta().sensitive {
			cols = append(cols, f)
		}
	}
	lq := pr.lq
	probe := lq
	probe.Page, probe.PerPage = 1, 1
	first, err := rt.r.repo.List(ctx, probe)
	if err != nil {
		return 0, err
	}
	if first.Total > int64(rt.p.exportMax) {
		return 0, errExportTooBig
	}
	cw := csv.NewWriter(w)
	head := make([]string, len(cols))
	for i, f := range cols {
		head[i] = csvCell(f.meta().displayLabel())
	}
	if err := cw.Write(head); err != nil {
		return 0, err
	}
	env := rt.env(false)
	n := 0
	write := func(row *T) error {
		if n == rt.p.exportMax {
			return errExportTooBig
		}
		rec := make([]string, len(cols))
		for i, f := range cols {
			rec[i] = csvCell(cellText(f.cell(ctx, env, row)))
		}
		n++
		return cw.Write(rec)
	}
	if s, ok := rt.r.repo.(Streamer[T]); ok {
		err = s.Each(ctx, lq, write)
	} else {
		lq.PerPage = 100
		for lq.Page = 1; ; lq.Page++ {
			page, lerr := rt.r.repo.List(ctx, lq)
			if lerr != nil {
				err = lerr
				break
			}
			for i := range page.Items {
				if err = write(&page.Items[i]); err != nil {
					break
				}
			}
			if err != nil || !page.HasNext || len(page.Items) == 0 {
				break
			}
		}
	}
	cw.Flush()
	if err == nil {
		err = cw.Error()
	}
	return n, err
}

func (p *Panel) serveExport(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	m := rt.res.info()
	q := parseIndexQuery(r.URL.Query())
	ev := audit.Event{Action: "admin." + m.kind + ".export", Resource: m.kind, Metadata: map[string]any{"panel": p.id, "query": q.values(m.perPage)}}
	for _, perm := range []rbac.Permission{rbac.Permission(m.kind + ":list"), rbac.Permission(m.kind + ":export")} {
		if err := p.require(ctx, perm, nil); err != nil {
			p.recordDenied(ctx, ev)
			httpError(w, err)
			return
		}
	}
	pw := &pendingWriter{w: w, name: m.slug + ".csv"}
	n, err := rt.res.export(ctx, q, pw)
	ev.Metadata["rows"] = n
	if errors.Is(err, errExportTooBig) && !pw.started {
		ev.Outcome = audit.Failure
		p.recordOutside(ctx, ev)
		http.Error(w, "This export matches more rows than one export may hold. Narrow the filters and try again.", http.StatusUnprocessableEntity)
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "admin: export failed", "resource", m.slug, "err", err)
		ev.Outcome = audit.Failure
		p.recordOutside(ctx, ev)
		if !pw.started {
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}
	ev.Outcome = audit.Success
	p.recordOutside(ctx, ev)
	pw.flush()
}

// pendingWriter holds the CSV until it is large enough to stream, so a
// failure early on still gets a clean error response.
type pendingWriter struct {
	w       http.ResponseWriter
	name    string
	buf     []byte
	started bool
}

const exportBuffer = 64 << 10

func (pw *pendingWriter) start() {
	if pw.started {
		return
	}
	pw.started = true
	h := pw.w.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="`+pw.name+`"`)
	h.Set("Cache-Control", "no-store")
	pw.w.WriteHeader(http.StatusOK)
	_, _ = pw.w.Write(pw.buf)
	pw.buf = nil
}

func (pw *pendingWriter) Write(b []byte) (int, error) {
	if pw.started {
		return pw.w.Write(b)
	}
	pw.buf = append(pw.buf, b...)
	if len(pw.buf) >= exportBuffer {
		pw.start()
	}
	return len(b), nil
}

func (pw *pendingWriter) flush() { pw.start() }
