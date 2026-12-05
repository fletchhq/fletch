package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/fletchhq/fletch/ai/schema"
)

// Tool is a function a model can call. Its method set uses only standard
// library types, so a type from another module (an MCP tool, say) can be a
// Tool without importing this package.
type Tool interface {
	Name() string
	Description() string
	// InputSchema is the JSON Schema of the arguments object.
	InputSchema() json.RawMessage
	Call(ctx context.Context, args json.RawMessage) (json.RawMessage, error)
}

// ToolOutputSchema is a Tool that describes its result.
type ToolOutputSchema interface {
	OutputSchema() json.RawMessage
}

// ToolAnnotated is a Tool that says whether it changes anything.
type ToolAnnotated interface {
	ReadOnly() bool
	Destructive() bool
}

// ToolApproval is a Tool whose calls may need a person's approval.
type ToolApproval interface {
	NeedsApproval(ctx context.Context, args json.RawMessage) bool
}

// ToolAuthorizer is a Tool that checks the caller before each call. An
// error is returned to the model as the tool's result.
type ToolAuthorizer interface {
	Authorize(ctx context.Context) error
}

// ToolDeferred is a Tool that is loaded only when a tool search finds it.
type ToolDeferred interface {
	Deferred() bool
}

// HostedTool is a tool a provider runs itself, such as web search. Only a
// model of that provider can take it.
type HostedTool interface {
	Tool
	HostedBy() string
}

// NativeToolSearch is a Model whose provider loads deferred tools itself.
// Other models get the search_tools meta-tool instead.
type NativeToolSearch interface {
	NativeToolSearch() bool
}

// ToolOption configures NewTool.
type ToolOption func(*toolConfig)

type toolConfig struct {
	readOnly, destructive, deferred bool
	approval                        bool
	approvalIf                      []func(ctx context.Context, in any) bool
	timeout                         time.Duration
}

// ReadOnly marks a tool that changes nothing.
func ReadOnly() ToolOption { return func(c *toolConfig) { c.readOnly = true } }

// Destructive marks a tool whose effects cannot be undone.
func Destructive() ToolOption { return func(c *toolConfig) { c.destructive = true } }

// RequireApproval makes calls wait for approval: every call, or with
// predicates, the calls for which one of them returns true. A predicate
// gets the decoded input, the In of NewTool.
func RequireApproval(pred ...func(ctx context.Context, in any) bool) ToolOption {
	return func(c *toolConfig) { c.approval = true; c.approvalIf = append(c.approvalIf, pred...) }
}

// ToolTimeout bounds each call.
func ToolTimeout(d time.Duration) ToolOption { return func(c *toolConfig) { c.timeout = d } }

// Deferred makes a tool eligible for tool search.
func Deferred() ToolOption { return func(c *toolConfig) { c.deferred = true } }

// TypedTool is a Tool built from a Go function by NewTool.
type TypedTool[In, Out any] struct {
	name, desc string
	fn         func(ctx context.Context, in In) (Out, error)
	in         *schema.Schema
	out        json.RawMessage
	cfg        toolConfig
}

// NewTool returns a tool that decodes and validates its arguments into In,
// calls fn, and encodes its Out as JSON. In must be a struct or a map;
// NewTool panics otherwise, because that is a programming error.
func NewTool[In, Out any](name, desc string, fn func(ctx context.Context, in In) (Out, error), opts ...ToolOption) *TypedTool[In, Out] {
	in, err := schema.For[In]()
	if err != nil {
		panic(fmt.Sprintf("ai.NewTool(%q): %v", name, err))
	}
	var top struct {
		Type any `json:"type"`
	}
	if json.Unmarshal(in.JSON, &top) != nil || top.Type != "object" {
		panic(fmt.Sprintf("ai.NewTool(%q): input %s is not an object", name, reflect.TypeFor[In]()))
	}
	t := &TypedTool[In, Out]{name: name, desc: desc, fn: fn, in: in}
	if out, err := schema.Generate(reflect.TypeFor[Out](), schema.Options{Strict: true}); err == nil {
		t.out, _ = json.Marshal(out)
	}
	for _, o := range opts {
		o(&t.cfg)
	}
	return t
}

// Name returns the tool's name.
func (t *TypedTool[In, Out]) Name() string { return t.name }

// Description returns the tool's description.
func (t *TypedTool[In, Out]) Description() string { return t.desc }

// InputSchema returns the strict JSON Schema of In.
func (t *TypedTool[In, Out]) InputSchema() json.RawMessage { return t.in.JSON }

// OutputSchema returns the JSON Schema of Out.
func (t *TypedTool[In, Out]) OutputSchema() json.RawMessage { return t.out }

// ReadOnly reports the ReadOnly option.
func (t *TypedTool[In, Out]) ReadOnly() bool { return t.cfg.readOnly }

// Destructive reports the Destructive option.
func (t *TypedTool[In, Out]) Destructive() bool { return t.cfg.destructive }

// Deferred reports the Deferred option.
func (t *TypedTool[In, Out]) Deferred() bool { return t.cfg.deferred }

// NeedsApproval applies the RequireApproval option to one call.
func (t *TypedTool[In, Out]) NeedsApproval(ctx context.Context, args json.RawMessage) bool {
	if !t.cfg.approval {
		return false
	}
	if len(t.cfg.approvalIf) == 0 {
		return true
	}
	in, err := t.decode(args)
	if err != nil {
		return true
	}
	for _, p := range t.cfg.approvalIf {
		if p(ctx, in) {
			return true
		}
	}
	return false
}

func (t *TypedTool[In, Out]) decode(args json.RawMessage) (In, error) {
	var in In
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if err := t.in.Validate(args); err != nil {
		return in, &ToolCallError{Tool: t.name, Args: args, Err: err}
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return in, &ToolCallError{Tool: t.name, Args: args, Err: err}
	}
	return in, nil
}

// Call decodes args, runs the function, and encodes its result. Arguments
// that do not match the schema return a *ToolCallError.
func (t *TypedTool[In, Out]) Call(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	in, err := t.decode(args)
	if err != nil {
		return nil, err
	}
	if t.cfg.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.cfg.timeout)
		defer cancel()
	}
	out, err := t.fn(ctx, in)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// Toolset is a set of tools with unique names.
type Toolset struct {
	tools  []Tool
	byName map[string]Tool
}

// Tools builds a Toolset. An empty or duplicate name is an error.
func Tools(ts ...Tool) (*Toolset, error) {
	s := &Toolset{byName: make(map[string]Tool, len(ts))}
	for _, t := range ts {
		if t == nil {
			return nil, errors.New("ai: nil tool")
		}
		n := t.Name()
		if n == "" {
			return nil, errors.New("ai: tool with no name")
		}
		if _, dup := s.byName[n]; dup {
			return nil, fmt.Errorf("ai: two tools are named %q", n)
		}
		s.byName[n] = t
		s.tools = append(s.tools, t)
	}
	return s, nil
}

// Tools lists the tools in the order given.
func (s *Toolset) Tools() []Tool { return slices.Clone(s.tools) }

// Lookup returns the tool named name.
func (s *Toolset) Lookup(name string) (Tool, bool) {
	t, ok := s.byName[name]
	return t, ok
}

// Deferred lists the tools that are loaded only through tool search.
func (s *Toolset) Deferred() []Tool {
	var out []Tool
	for _, t := range s.tools {
		if isDeferred(t) {
			out = append(out, t)
		}
	}
	return out
}

func isDeferred(t Tool) bool {
	d, ok := t.(ToolDeferred)
	return ok && d.Deferred()
}

// DefaultToolSearchThreshold is how many deferred tools a toolset holds
// before they are loaded through tool search.
const DefaultToolSearchThreshold = 20

// SearchToolsName is the name of the emulated tool-search meta-tool.
const SearchToolsName = "search_tools"

// toolSearch is the search_tools meta-tool for models without native tool
// search. It ranks deferred tools with BM25 over their names and
// descriptions and loads the ones it returns for the following steps.
type toolSearch struct {
	docs   []searchDoc
	df     map[string]int
	avgLen float64
	loaded map[string]bool
}

type searchDoc struct {
	tool  Tool
	terms map[string]int
	n     int
}

func newToolSearch(tools []Tool) *toolSearch {
	s := &toolSearch{df: map[string]int{}, loaded: map[string]bool{}}
	total := 0
	for _, t := range tools {
		d := searchDoc{tool: t, terms: map[string]int{}}
		for _, w := range tokenize(strings.NewReplacer("_", " ", "-", " ").Replace(t.Name()) + " " + t.Name() + " " + t.Description()) {
			if d.terms[w] == 0 {
				s.df[w]++
			}
			d.terms[w]++
			d.n++
		}
		total += d.n
		s.docs = append(s.docs, d)
	}
	if len(s.docs) > 0 {
		s.avgLen = float64(total) / float64(len(s.docs))
	}
	return s
}

func (s *toolSearch) Name() string { return SearchToolsName }
func (s *toolSearch) Description() string {
	return "Search the available tools by what they do. Tools it returns can be called in the following steps."
}
func (s *toolSearch) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Words for what the tool should do"},"limit":{"type":["integer","null"],"description":"Most tools to return (default 5)"}},"required":["query","limit"],"additionalProperties":false}`)
}
func (s *toolSearch) ReadOnly() bool    { return true }
func (s *toolSearch) Destructive() bool { return false }

type toolHit struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Score       float64 `json:"score"`
}

func (s *toolSearch) Call(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
	var in struct {
		Query string `json:"query"`
		Limit *int   `json:"limit"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, &ToolCallError{Tool: SearchToolsName, Args: args, Err: err}
	}
	limit := 5
	if in.Limit != nil && *in.Limit > 0 {
		limit = *in.Limit
	}
	hits := s.search(in.Query, limit)
	for _, h := range hits {
		s.loaded[h.Name] = true
	}
	return json.Marshal(map[string]any{"tools": hits})
}

func (s *toolSearch) search(query string, limit int) []toolHit {
	const k1, b = 1.2, 0.75
	terms := tokenize(query)
	n := float64(len(s.docs))
	var hits []toolHit
	for _, d := range s.docs {
		score := 0.0
		for _, t := range terms {
			tf := float64(d.terms[t])
			if tf == 0 {
				continue
			}
			df := float64(s.df[t])
			idf := math.Log(1 + (n-df+0.5)/(df+0.5))
			score += idf * tf * (k1 + 1) / (tf + k1*(1-b+b*float64(d.n)/s.avgLen))
		}
		if score > 0 {
			hits = append(hits, toolHit{Name: d.tool.Name(), Description: d.tool.Description(), Score: math.Round(score*1000) / 1000})
		}
	}
	slices.SortStableFunc(hits, func(a, b toolHit) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true, "are": true,
	"is": true, "it": true, "to": true, "of": true, "in": true, "on": true, "an": true, "or": true,
	"be": true, "as": true, "by": true, "at": true, "from": true, "you": true, "your": true, "its": true,
}

// tokenize is the tokenizer of ax/docs.go, copied so the two rank alike.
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
