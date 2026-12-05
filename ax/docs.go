package ax

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"path"
	"slices"
	"strings"
	"unicode"
)

// DocSection is one heading-delimited section of a bundled Markdown doc.
type DocSection struct {
	// ID is the doc path without .md, plus #anchor below the top section,
	// such as "live-components#keyed-lists".
	ID    string         `json:"id"`
	Path  string         `json:"path"`
	Title string         `json:"title"`
	Text  string         `json:"text"`
	Len   int            `json:"len"`
	Terms map[string]int `json:"terms"`
}

// DocIndex is an offline BM25 index over the bundled docs. `fletch ax sync`
// writes it to .fletch/docs.index.json.
type DocIndex struct {
	Version string `json:"version"`
	// Modules are the modules other than Fletch whose docs are indexed, as
	// module@version.
	Modules  []string     `json:"modules,omitempty"`
	Sections []DocSection `json:"sections"`

	df     map[string]int
	avgLen float64
}

// DocHit is one search result.
type DocHit struct {
	ID      string  `json:"id"`
	Path    string  `json:"path"`
	Title   string  `json:"title"`
	Score   float64 `json:"score"`
	Snippet string  `json:"snippet"`
}

// BuildDocIndex indexes every .md file in fsys, one entry per section.
func BuildDocIndex(fsys fs.FS, version string) (*DocIndex, error) {
	ix := &DocIndex{Version: version}
	if err := ix.add(fsys, ""); err != nil {
		return nil, err
	}
	ix.prepare()
	return ix, nil
}

// add indexes every .md file in fsys, its path under prefix when one is
// given.
func (ix *DocIndex) add(fsys fs.FS, prefix string) error {
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(name) != ".md" {
			return err
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		if prefix != "" {
			name = prefix + "/" + name
		}
		ix.Sections = append(ix.Sections, splitSections(name, string(b))...)
		return nil
	})
	if err != nil {
		return fmt.Errorf("ax: index docs: %w", err)
	}
	return nil
}

// LoadDocIndex reads an index written as JSON.
func LoadDocIndex(b []byte) (*DocIndex, error) {
	var ix DocIndex
	if err := json.Unmarshal(b, &ix); err != nil {
		return nil, fmt.Errorf("ax: read docs index: %w", err)
	}
	ix.prepare()
	return &ix, nil
}

func (ix *DocIndex) prepare() {
	ix.df = map[string]int{}
	total := 0
	for _, s := range ix.Sections {
		total += s.Len
		for t := range s.Terms {
			ix.df[t]++
		}
	}
	if len(ix.Sections) > 0 {
		ix.avgLen = float64(total) / float64(len(ix.Sections))
	}
}

// Search ranks sections against query with BM25 and returns at most limit
// hits with a positive score.
func (ix *DocIndex) Search(query string, limit int) []DocHit {
	const k1, b = 1.2, 0.75
	terms := tokenize(query)
	n := float64(len(ix.Sections))
	var hits []DocHit
	for _, s := range ix.Sections {
		score := 0.0
		for _, t := range terms {
			tf := float64(s.Terms[t])
			if tf == 0 {
				continue
			}
			df := float64(ix.df[t])
			idf := math.Log(1 + (n-df+0.5)/(df+0.5))
			score += idf * tf * (k1 + 1) / (tf + k1*(1-b+b*float64(s.Len)/ix.avgLen))
		}
		if score > 0 {
			hits = append(hits, DocHit{ID: s.ID, Path: s.Path, Title: s.Title, Score: math.Round(score*1000) / 1000, Snippet: snippet(s.Text, terms)})
		}
	}
	slices.SortStableFunc(hits, func(a, b DocHit) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// splitSections cuts a Markdown file at headings outside code fences.
func splitSections(name, src string) []DocSection {
	base := strings.TrimSuffix(name, ".md")
	var out []DocSection
	docTitle, title, anchor := base, "", ""
	var body strings.Builder
	flush := func() {
		text := strings.TrimSpace(body.String())
		body.Reset()
		if text == "" && title == "" {
			return
		}
		id, full := base, docTitle
		if anchor != "" {
			id += "#" + anchor
			full += " › " + title
		}
		counts := map[string]int{}
		for _, t := range tokenize(text) {
			counts[t]++
		}
		for _, t := range tokenize(full) {
			counts[t] += 2
		}
		size := 0
		for _, c := range counts {
			size += c
		}
		out = append(out, DocSection{ID: id, Path: name, Title: full, Text: text, Len: size, Terms: counts})
	}
	fence := false
	first := true
	for line := range strings.Lines(src) {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			fence = !fence
		}
		if !fence && strings.HasPrefix(trimmed, "#") {
			level := len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
			heading := strings.TrimSpace(trimmed[level:])
			if level == 1 && first {
				docTitle, first = heading, false
				continue
			}
			if level <= 3 {
				flush()
				title, anchor = heading, slug(heading)
				continue
			}
		}
		body.WriteString(line)
	}
	flush()
	return out
}

func slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true, "are": true,
	"is": true, "it": true, "to": true, "of": true, "in": true, "on": true, "an": true, "or": true,
	"be": true, "as": true, "by": true, "at": true, "from": true, "you": true, "your": true, "its": true,
}

func tokenize(s string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len(w) < 2 || stopwords[w] {
			continue
		}
		if len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") {
			w = w[:len(w)-1]
		}
		out = append(out, w)
	}
	return out
}

// snippet returns about 200 bytes of text around the first query term.
func snippet(text string, terms []string) string {
	flat := strings.Join(strings.Fields(text), " ")
	lower := strings.ToLower(flat)
	at := 0
	for _, t := range terms {
		if i := strings.Index(lower, t); i >= 0 {
			at = i
			break
		}
	}
	start := max(0, at-60)
	for start > 0 && flat[start-1] != ' ' {
		start--
	}
	end := min(len(flat), start+200)
	for end < len(flat) && flat[end] != ' ' {
		end++
	}
	out := flat[start:end]
	if start > 0 {
		out = "…" + out
	}
	if end < len(flat) {
		out += "…"
	}
	return out
}
