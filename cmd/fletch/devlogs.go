package main

import (
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/ax"
)

// Log levels, lowest first, as the logs and browser_logs tools filter them.
var logLevels = []string{"debug", "info", "warn", "error"}

// lineLevelRE finds the level of a slog text (level=WARN) or JSON
// ("level":"WARN") line, or of a line that starts with the level.
var lineLevelRE = regexp.MustCompile(`(?i)(?:\blevel"?\s*[=:]\s*"?|^\s*\[?)(debug|info|warning|warn|error|err|fatal|panic)\b`)

// lineLevel is the index in logLevels of a log line's level, or -1.
func lineLevel(line string) int {
	m := lineLevelRE.FindStringSubmatch(line)
	if m == nil {
		return -1
	}
	return levelIndex(m[1])
}

func levelIndex(level string) int {
	switch strings.ToLower(level) {
	case "debug":
		return 0
	case "info", "log":
		return 1
	case "warn", "warning":
		return 2
	case "error", "err", "fatal", "panic":
		return 3
	}
	return -1
}

// logFilter keeps lines that contain a text, are at or above a level, and
// arrived after a time. Lines without a level fail a level filter.
type logFilter struct {
	contains string
	minLevel int
	since    time.Time
}

func (f logFilter) keeps(line string) bool {
	if f.contains != "" && !strings.Contains(line, f.contains) {
		return false
	}
	return f.minLevel <= 0 || lineLevel(line) >= f.minLevel
}

// newLogFilter reads the level and since arguments; since is a duration
// back from now ("5m") or an RFC 3339 time.
func newLogFilter(level, since string, now time.Time) (logFilter, *ax.ToolError) {
	var f logFilter
	if level != "" {
		if f.minLevel = levelIndex(level); f.minLevel < 0 || level == "log" {
			return f, &ax.ToolError{Code: "bad_arguments", Message: "level must be one of " + strings.Join(logLevels, ", ")}
		}
	}
	if since != "" {
		if d, err := time.ParseDuration(since); err == nil && d >= 0 {
			f.since = now.Add(-d)
		} else if t, err := time.Parse(time.RFC3339, since); err == nil {
			f.since = t
		} else {
			return f, &ax.ToolError{Code: "bad_arguments", Message: "since must be a duration such as 5m or an RFC 3339 time", Hint: "got " + since}
		}
	}
	return f, nil
}

const (
	// browserLogsPath is where the dev client posts console output.
	browserLogsPath = "/_fletch/dev/browser-logs"
	browserLogMax   = 500
	browserPostMax  = 64 << 10
	browserBatchMax = 50
	browserTextMax  = 4 << 10
	browserStackMax = 8 << 10
)

// browserLog is one console call, uncaught error, or unhandled rejection
// the dev client saw.
type browserLog struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
	// Kind is "console", "error", or "unhandledrejection".
	Kind   string `json:"kind"`
	URL    string `json:"url,omitempty"`
	Source string `json:"source,omitempty"`
	Stack  string `json:"stack,omitempty"`
}

// browserRing keeps the last browserLogMax browser logs.
type browserRing struct {
	mu      sync.Mutex
	entries []browserLog
}

func (b *browserRing) add(e ...browserLog) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = append(b.entries, e...)
	if over := len(b.entries) - browserLogMax; over > 0 {
		b.entries = slices.Delete(b.entries, 0, over)
	}
}

// filter returns the last n entries f keeps, oldest first.
func (b *browserRing) filter(n int, f logFilter) []browserLog {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []browserLog{}
	for i := len(b.entries) - 1; i >= 0 && len(out) < n; i-- {
		e := b.entries[i]
		if !f.since.IsZero() && e.Time.Before(f.since) {
			break
		}
		if levelIndex(e.Level) >= f.minLevel {
			out = append(out, e)
		}
	}
	slices.Reverse(out)
	return out
}

// serveHTTP takes a batch of logs from a page fletch dev served. Only a
// same-origin POST of JSON is accepted, so another site open in the
// browser cannot write into the buffer an agent reads.
func (b *browserRing) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "send application/json", http.StatusUnsupportedMediaType)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || !strings.EqualFold(u.Host, r.Host) {
			http.Error(w, "cross-origin logs are refused", http.StatusForbidden)
			return
		}
	} else if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		http.Error(w, "cross-site logs are refused", http.StatusForbidden)
		return
	}
	var batch []browserLog
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, browserPostMax)).Decode(&batch); err != nil {
		http.Error(w, "bad log batch", http.StatusBadRequest)
		return
	}
	if len(batch) > browserBatchMax {
		batch = batch[:browserBatchMax]
	}
	now := time.Now()
	kept := batch[:0]
	for _, e := range batch {
		if levelIndex(e.Level) < 0 {
			e.Level = "info"
		}
		e.Level = logLevels[levelIndex(e.Level)]
		switch e.Kind {
		case "error", "unhandledrejection":
		default:
			e.Kind = "console"
		}
		e.Time = now
		e.Message = truncate(e.Message, browserTextMax)
		e.Stack = truncate(e.Stack, browserStackMax)
		e.URL = truncate(e.URL, 2<<10)
		e.Source = truncate(e.Source, 2<<10)
		kept = append(kept, e)
	}
	b.add(kept...)
	w.WriteHeader(http.StatusNoContent)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && cut < len(s) && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}
