// Package domainstest is the conformance suite for domains.Store and
// domains.Writer implementations.
package domainstest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/domains"
)

// StoreWriter is a store that can also save.
type StoreWriter interface {
	domains.Store
	domains.Writer
}

// RunStoreSuite checks a read-only Store. newStore returns a store with
// its own isolated state holding exactly seed, and registers any cleanup
// with t.Cleanup.
func RunStoreSuite(t *testing.T, newStore func(t *testing.T, seed ...domains.Domain) domains.Store) {
	t.Helper()
	t.Run("UnknownIsErrNotFound", func(t *testing.T) {
		s := newStore(t, sample("a.example.com", domains.StateActive))
		if _, err := s.Lookup(t.Context(), "b.example.com"); !errors.Is(err, domains.ErrNotFound) {
			t.Fatalf("Lookup(unknown) error = %v, want ErrNotFound", err)
		}
	})
	t.Run("LookupReturnsSeed", func(t *testing.T) {
		want := []domains.Domain{
			sample("shop.example.com", domains.StateActive),
			sample("example.org", domains.StatePendingDNS),
			sample("xn--bcher-kva.example", domains.StateSuspended),
		}
		s := newStore(t, want...)
		for _, w := range want {
			got, err := s.Lookup(t.Context(), w.Host)
			if err != nil {
				t.Fatalf("Lookup(%s): %v", w.Host, err)
			}
			equal(t, got, w)
		}
	})
	t.Run("ExactHostMatch", func(t *testing.T) {
		s := newStore(t, sample("shop.example.com", domains.StateActive))
		for _, h := range []string{"example.com", "x.shop.example.com", "shop.example.co"} {
			if _, err := s.Lookup(t.Context(), h); !errors.Is(err, domains.ErrNotFound) {
				t.Errorf("Lookup(%s) error = %v, want ErrNotFound", h, err)
			}
		}
	})
}

// RunWriterSuite checks a Store that is also a Writer, then runs
// RunStoreSuite over stores filled through Save. newStore returns an empty
// store with its own isolated state.
func RunWriterSuite(t *testing.T, newStore func(t *testing.T) StoreWriter) {
	t.Helper()
	RunStoreSuite(t, func(t *testing.T, seed ...domains.Domain) domains.Store {
		t.Helper()
		s := newStore(t)
		for _, d := range seed {
			if err := s.Save(t.Context(), d); err != nil {
				t.Fatalf("Save(%s): %v", d.Host, err)
			}
		}
		return s
	})
	t.Run("SaveReplaces", func(t *testing.T) {
		s := newStore(t)
		d := sample("shop.example.com", domains.StatePendingDNS)
		save(t, s, d)
		d.State, d.Failures, d.LastProblem = domains.StateDegraded, 3, "a_mismatch"
		d.DegradedAt = d.CreatedAt.Add(time.Hour)
		save(t, s, d)
		got, err := s.Lookup(t.Context(), d.Host)
		if err != nil {
			t.Fatal(err)
		}
		equal(t, got, d)
	})
	// A store may fill a zero CreatedAt; the optional times must stay zero.
	t.Run("ZeroTimesRoundTrip", func(t *testing.T) {
		s := newStore(t)
		d := domains.Domain{Host: "bare.example.com", TenantID: "t", State: domains.StatePendingDNS, Token: "tok", CreatedAt: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
		save(t, s, d)
		got, err := s.Lookup(t.Context(), d.Host)
		if err != nil {
			t.Fatal(err)
		}
		equal(t, got, d)
	})
	t.Run("ConcurrentSaveAndLookup", func(t *testing.T) {
		s := newStore(t)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				h := fmt.Sprintf("n%d.example.com", i)
				d := sample(h, domains.StateActive)
				if err := s.Save(context.WithoutCancel(t.Context()), d); err != nil {
					t.Errorf("Save(%s): %v", h, err)
					return
				}
				if _, err := s.Lookup(t.Context(), h); err != nil {
					t.Errorf("Lookup(%s): %v", h, err)
				}
			})
		}
		wg.Wait()
	})
}

func sample(host string, st domains.State) domains.Domain {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	return domains.Domain{
		Host:        host,
		TenantID:    "tenant-" + host,
		State:       st,
		Apex:        host == "example.org",
		Token:       "token-" + host,
		CreatedAt:   base,
		VerifiedAt:  base.Add(time.Minute),
		CheckedAt:   base.Add(2 * time.Minute),
		Failures:    1,
		LastProblem: "txt_missing",
	}
}

func save(t *testing.T, s domains.Writer, d domains.Domain) {
	t.Helper()
	if err := s.Save(t.Context(), d); err != nil {
		t.Fatalf("Save(%s): %v", d.Host, err)
	}
}

// equal compares field by field, with time.Time.Equal so a store may
// return times in another location or at microsecond precision.
func equal(t *testing.T, got, want domains.Domain) {
	t.Helper()
	sameTime := func(a, b time.Time) bool { return a.Truncate(time.Microsecond).Equal(b.Truncate(time.Microsecond)) }
	if got.Host != want.Host || got.TenantID != want.TenantID || got.State != want.State || got.Apex != want.Apex ||
		got.Token != want.Token || got.Failures != want.Failures || got.LastProblem != want.LastProblem ||
		!sameTime(got.CreatedAt, want.CreatedAt) || !sameTime(got.VerifiedAt, want.VerifiedAt) ||
		!sameTime(got.CheckedAt, want.CheckedAt) || !sameTime(got.DegradedAt, want.DegradedAt) {
		t.Errorf("domain = %+v\nwant     %+v", got, want)
	}
}
