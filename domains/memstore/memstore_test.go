package memstore_test

import (
	"errors"
	"testing"

	"github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/domains/domainstest"
	"github.com/fletchhq/fletch/domains/memstore"
)

func TestConformance(t *testing.T) {
	domainstest.RunWriterSuite(t, func(*testing.T) domainstest.StoreWriter { return memstore.New() })
	domainstest.RunStoreSuite(t, func(_ *testing.T, seed ...domains.Domain) domains.Store { return memstore.New(seed...) })
}

func TestDeleteAndList(t *testing.T) {
	s := memstore.New(domains.Domain{Host: "b.example.com"}, domains.Domain{Host: "a.example.com"})
	ds, _ := s.List(t.Context())
	if len(ds) != 2 || ds[0].Host != "a.example.com" || ds[1].Host != "b.example.com" {
		t.Fatalf("List = %+v", ds)
	}
	if err := s.Delete(t.Context(), "a.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(t.Context(), "a.example.com"); !errors.Is(err, domains.ErrNotFound) {
		t.Fatalf("second Delete = %v", err)
	}
	if _, err := s.Lookup(t.Context(), "a.example.com"); !errors.Is(err, domains.ErrNotFound) {
		t.Fatalf("Lookup after Delete = %v", err)
	}
	if err := s.Save(t.Context(), domains.Domain{}); !errors.Is(err, domains.ErrInvalidHost) {
		t.Fatalf("Save(empty host) = %v", err)
	}
	var zero memstore.Store
	if _, err := zero.Lookup(t.Context(), "x.example.com"); !errors.Is(err, domains.ErrNotFound) {
		t.Fatalf("zero Store = %v", err)
	}
}
