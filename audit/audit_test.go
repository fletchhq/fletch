package audit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestMemoryRecorderDefaultsAndCopies(t *testing.T) {
	var m MemoryRecorder
	meta := map[string]any{"k": 1}
	if err := m.Record(context.Background(), Event{Actor: "u1", Action: "invoice.void", Resource: "invoice/1", Metadata: meta}); err != nil {
		t.Fatal(err)
	}
	meta["k"] = 2
	evs := m.Events()
	if len(evs) != 1 || evs[0].Outcome != Success || evs[0].Time.IsZero() || evs[0].Time.Location() != time.UTC || evs[0].Metadata["k"] != 1 {
		t.Fatalf("%+v", evs)
	}
	evs[0].Actor = "mutated"
	if m.Events()[0].Actor != "u1" {
		t.Fatal("Events must return a copy")
	}
}

func TestValidate(t *testing.T) {
	var m MemoryRecorder
	for _, e := range []Event{{}, {Action: " "}, {Action: "x", Outcome: "weird"}} {
		if err := m.Record(context.Background(), e); !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("%+v: %v", e, err)
		}
	}
	if len(m.Events()) != 0 {
		t.Fatal("invalid events were stored")
	}
	if err := m.Record(context.Background(), Event{Action: "x", Outcome: Denied}); err != nil {
		t.Fatal(err)
	}
}

func TestRecordFillsFromContext(t *testing.T) {
	var m MemoryRecorder
	ctx := WithIP(WithRequestID(WithActor(WithRecorder(context.Background(), &m), "u9"), "req-1"), "203.0.113.4")
	if err := Record(ctx, Event{Action: "login"}); err != nil {
		t.Fatal(err)
	}
	if err := Record(ctx, Event{Action: "login", Actor: "explicit", IP: "10.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	evs := m.Events()
	if evs[0].Actor != "u9" || evs[0].RequestID != "req-1" || evs[0].IP != "203.0.113.4" {
		t.Fatalf("%+v", evs[0])
	}
	if evs[1].Actor != "explicit" || evs[1].IP != "10.0.0.1" || evs[1].RequestID != "req-1" {
		t.Fatalf("%+v", evs[1])
	}
	if err := Record(context.Background(), Event{Action: "x"}); !errors.Is(err, ErrNoRecorder) {
		t.Fatalf("%v", err)
	}
}

func TestMiddleware(t *testing.T) {
	var m MemoryRecorder
	h := Middleware(&m)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := Record(r.Context(), Event{Actor: "u", Action: "view"}); err != nil {
			t.Error(err)
		}
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "198.51.100.2:4000"
	req.Header.Set("X-Request-Id", "rid-7")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if e := m.Events()[0]; e.IP != "198.51.100.2" || e.RequestID != "rid-7" {
		t.Fatalf("%+v", e)
	}
}

func TestMemoryRecorderConcurrent(t *testing.T) {
	var m MemoryRecorder
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = m.Record(context.Background(), Event{Action: "a"}) }()
	}
	wg.Wait()
	if len(m.Events()) != 50 {
		t.Fatal(len(m.Events()))
	}
}
