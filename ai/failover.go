package ai

import (
	"context"
	"errors"
	"iter"
)

// Failover returns a Model that tries primary, then each fallback in turn,
// after a Failoverable error. A stream fails over only before its first
// content event; an error after that ends the stream. A request with a
// HostedTool goes only to models of the tool's provider. Each switch is
// reported as a FailoverEvent.
//
// Provider and ID are the primary's.
func Failover(primary Model, fallbacks ...Model) Model {
	return &failover{models: append([]Model{primary}, fallbacks...)}
}

type failover struct{ models []Model }

func (f *failover) Provider() string { return f.models[0].Provider() }
func (f *failover) ID() string       { return f.models[0].ID() }

// NativeToolSearch is true when every candidate loads deferred tools
// itself.
func (f *failover) NativeToolSearch() bool {
	for _, m := range f.models {
		if n, ok := m.(NativeToolSearch); !ok || !n.NativeToolSearch() {
			return false
		}
	}
	return true
}

// candidates are the models that can take req's hosted tools.
func (f *failover) candidates(req *Request) []Model {
	providers := hostedProviders(req.Tools)
	if len(providers) == 0 {
		return f.models
	}
	var out []Model
	for _, m := range f.models {
		if acceptsHosted(m, providers) {
			out = append(out, m)
		}
	}
	return out
}

func hostedProviders(ts []Tool) []string {
	var out []string
	for _, t := range ts {
		if h, ok := t.(HostedTool); ok {
			out = append(out, h.HostedBy())
		}
	}
	return out
}

func acceptsHosted(m Model, providers []string) bool {
	if f, ok := m.(*failover); ok {
		for _, c := range f.models {
			if acceptsHosted(c, providers) {
				return true
			}
		}
		return false
	}
	for _, p := range providers {
		if p != m.Provider() {
			return false
		}
	}
	return true
}

var errNoCandidate = errors.New("ai: failover has no model of the hosted tools' provider")

func label(m Model) string { return m.Provider() + "/" + m.ID() }

func (f *failover) Generate(ctx context.Context, req *Request) (*Response, error) {
	cands := f.candidates(req)
	if len(cands) == 0 {
		return nil, errors.Join(ErrInvalidRequest, errNoCandidate)
	}
	var err error
	for i, m := range cands {
		var res *Response
		res, err = m.Generate(ctx, req)
		if err == nil || !Failoverable(err) || i == len(cands)-1 {
			return res, err
		}
		emit(ctx, FailoverEvent{From: label(m), To: label(cands[i+1]), Err: err})
	}
	return nil, err
}

func (f *failover) Stream(ctx context.Context, req *Request) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		cands := f.candidates(req)
		if len(cands) == 0 {
			yield(nil, errors.Join(ErrInvalidRequest, errNoCandidate))
			return
		}
		for i, m := range cands {
			content := false
			var failed error
			for e, err := range m.Stream(ctx, req) {
				if err != nil {
					if content || !Failoverable(err) || i == len(cands)-1 {
						yield(nil, err)
						return
					}
					failed = err
					break
				}
				if isContent(e) {
					content = true
				}
				if !yield(e, nil) {
					return
				}
			}
			if failed == nil {
				return
			}
			if !yield(FailoverEvent{From: label(m), To: label(cands[i+1]), Err: failed}, nil) {
				return
			}
		}
	}
}
