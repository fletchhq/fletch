package mail

import (
	"crypto/rand"
	"crypto/subtle"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DevHandler returns o.Handler().
func DevHandler(o *OutboxMailer) http.Handler { return o.Handler() }

// Handler serves a development mailbox for the outbox: the messages sent so
// far, newest first, one message with its headers, plain text, and HTML, and
// a button that clears the outbox. Mount it where the app is not public,
// with or without http.StripPrefix; its links are relative to the request.
// A message's HTML is shown in a sandboxed iframe without scripts. The clear
// POST needs the handler's random form token and a same-origin request.
func (o *OutboxMailer) Handler() http.Handler {
	return &devUI{o: o, token: rand.Text(), cop: http.NewCrossOriginProtection()}
}

type devUI struct {
	o     *OutboxMailer
	token string
	cop   *http.CrossOriginProtection
}

type devList struct {
	Entries []devEntry
	CSRF    string
}

type devEntry struct {
	ID int
	At time.Time
	Message
}

func (d *devUI) entries() []devEntry {
	d.o.mu.Lock()
	defer d.o.mu.Unlock()
	out := make([]devEntry, len(d.o.sent))
	for i, m := range d.o.sent {
		out[len(out)-1-i] = devEntry{ID: i + 1, At: d.o.at[i], Message: m.clone()}
	}
	return out
}

func (d *devUI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "script-src 'none'; object-src 'none'; base-uri 'none'; form-action 'self'")
	switch r.Method {
	case http.MethodPost:
		if err := d.cop.Check(r); err != nil || !sameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(d.token)) != 1 {
			http.Error(w, "missing or invalid form token", http.StatusForbidden)
			return
		}
		if r.PostFormValue("action") != "clear" {
			http.Error(w, "unknown action", http.StatusBadRequest)
			return
		}
		d.o.Reset()
		h.Set("Location", "?")
		w.WriteHeader(http.StatusSeeOther)
	case http.MethodGet, http.MethodHead:
		entries := d.entries()
		if raw := r.URL.Query().Get("id"); raw != "" {
			id, err := strconv.Atoi(raw)
			if err != nil || id < 1 || id > len(entries) {
				http.NotFound(w, r)
				return
			}
			devTemplate.ExecuteTemplate(w, "message", entries[len(entries)-id])
			return
		}
		devTemplate.ExecuteTemplate(w, "list", devList{Entries: entries, CSRF: d.token})
	default:
		h.Set("Allow", "GET, HEAD, POST")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
	}
}

// sameOrigin reports whether r's Origin header, when present, has the
// request's scheme and host. CrossOriginProtection compares only the host,
// so an http page could otherwise post to the https mailbox on that host.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return strings.EqualFold(u.Scheme, scheme) && strings.EqualFold(u.Host, r.Host)
}

var devTemplate = template.Must(template.New("dev").Funcs(template.FuncMap{
	"time": func(t time.Time) string { return t.Format("2006-01-02 15:04:05") },
}).Parse(`
{{define "head"}}<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.}}</title>
<style>
body{font:15px/1.5 system-ui,sans-serif;margin:0;color:#1b1f24;background:#f6f7f9}
main{max-width:60rem;margin:0 auto;padding:1.5rem}
h1{font-size:1.25rem;margin:0}
header{display:flex;justify-content:space-between;align-items:center;margin-bottom:1rem}
table{width:100%;border-collapse:collapse;background:#fff;border:1px solid #d8dce1}
th,td{text-align:left;padding:.5rem .75rem;border-bottom:1px solid #e6e9ed;vertical-align:top}
th{font-weight:600;color:#59636e;white-space:nowrap}
a{color:#0b5cad}
button{font:inherit;padding:.35rem .8rem;border:1px solid #b9c0c8;border-radius:6px;background:#fff;cursor:pointer}
pre{background:#fff;border:1px solid #d8dce1;padding:1rem;white-space:pre-wrap;overflow-wrap:anywhere}
iframe{width:100%;height:28rem;border:1px solid #d8dce1;background:#fff}
.empty{color:#59636e;padding:2rem 0}
</style></head><body><main>{{end}}
{{define "list"}}{{template "head" "Dev mailbox"}}
<header><h1>Dev mailbox ({{len .Entries}})</h1>
<form method="post" action="?"><input type="hidden" name="action" value="clear"><input type="hidden" name="csrf" value="{{.CSRF}}"><button type="submit">Clear</button></form></header>
{{if .Entries}}<table><thead><tr><th>Sent</th><th>To</th><th>From</th><th>Subject</th></tr></thead><tbody>
{{range .Entries}}<tr><td>{{time .At}}</td><td>{{range $i, $a := .To}}{{if $i}}, {{end}}{{$a}}{{end}}</td><td>{{.From}}</td><td><a href="?id={{.ID}}">{{if .Subject}}{{.Subject}}{{else}}(no subject){{end}}</a></td></tr>
{{end}}</tbody></table>{{else}}<p class="empty">No messages yet.</p>{{end}}
</main></body></html>{{end}}
{{define "message"}}{{template "head" .Subject}}
<header><h1>{{if .Subject}}{{.Subject}}{{else}}(no subject){{end}}</h1><a href="?">All messages</a></header>
<table><tbody>
<tr><th>Sent</th><td>{{time .At}}</td></tr>
<tr><th>From</th><td>{{.From}}</td></tr>
{{if .To}}<tr><th>To</th><td>{{range $i, $a := .To}}{{if $i}}, {{end}}{{$a}}{{end}}</td></tr>{{end}}
{{if .CC}}<tr><th>Cc</th><td>{{range $i, $a := .CC}}{{if $i}}, {{end}}{{$a}}{{end}}</td></tr>{{end}}
{{if .BCC}}<tr><th>Bcc</th><td>{{range $i, $a := .BCC}}{{if $i}}, {{end}}{{$a}}{{end}}</td></tr>{{end}}
{{range $k, $v := .Headers}}<tr><th>{{$k}}</th><td>{{$v}}</td></tr>
{{end}}</tbody></table>
{{if .HTML}}<h2>HTML</h2><iframe sandbox="" referrerpolicy="no-referrer" srcdoc="{{.HTML}}"></iframe>{{end}}
{{if .Text}}<h2>Plain text</h2><pre>{{.Text}}</pre>{{end}}
</main></body></html>{{end}}
`))
