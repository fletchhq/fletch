// Package memstore is an in-memory domains.Store and domains.Writer, for
// tests, development, and single-process apps that load domains at boot.
package memstore

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/fletchhq/fletch/domains"
)

// Store holds domains in a map keyed by host. It is safe for concurrent
// use. The zero value is ready.
type Store struct {
	mu sync.RWMutex
	m  map[string]domains.Domain
}

var (
	_ domains.Store  = (*Store)(nil)
	_ domains.Writer = (*Store)(nil)
)

// New returns a Store holding ds.
func New(ds ...domains.Domain) *Store {
	s := &Store{}
	for _, d := range ds {
		if err := s.Save(context.Background(), d); err != nil {
			panic(err)
		}
	}
	return s
}

// Lookup implements domains.Store.
func (s *Store) Lookup(_ context.Context, host string) (domains.Domain, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.m[host]
	if !ok {
		return domains.Domain{}, domains.ErrNotFound
	}
	return d, nil
}

// Save implements domains.Writer. An empty Host is an error wrapping
// domains.ErrInvalidHost.
func (s *Store) Save(_ context.Context, d domains.Domain) error {
	if d.Host == "" {
		return fmt.Errorf("%w: empty host", domains.ErrInvalidHost)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]domains.Domain{}
	}
	s.m[d.Host] = d
	return nil
}

// Delete removes host. Deleting an unknown host returns
// domains.ErrNotFound.
func (s *Store) Delete(_ context.Context, host string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[host]; !ok {
		return domains.ErrNotFound
	}
	delete(s.m, host)
	return nil
}

// List returns every domain, sorted by host.
func (s *Store) List(context.Context) ([]domains.Domain, error) {
	s.mu.RLock()
	out := make([]domains.Domain, 0, len(s.m))
	for _, d := range s.m {
		out = append(out, d)
	}
	s.mu.RUnlock()
	slices.SortFunc(out, func(a, b domains.Domain) int { return strings.Compare(a.Host, b.Host) })
	return out, nil
}
