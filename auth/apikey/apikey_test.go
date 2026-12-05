package apikey

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func newManager() (*Manager, *MemoryStore, *time.Time) {
	now := t0
	s := NewMemoryStore()
	return &Manager{Store: s, Now: func() time.Time { return now }}, s, &now
}

func TestGenerateShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		k, err := Generate("fl_live_")
		if err != nil || !strings.HasPrefix(k, "fl_live_") || len(k) != len("fl_live_")+43 || seen[k] {
			t.Fatalf("%q %v", k, err)
		}
		seen[k] = true
	}
}

func TestCreateVerifyAndStoresOnlyTheHash(t *testing.T) {
	m, s, _ := newManager()
	ctx := context.Background()
	key, rec, err := m.Create(ctx, CreateParams{Name: "ci", Subject: "org_1", Scopes: []string{"read:orders"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Hash != Hash(key) || rec.Hint != key[len(key)-4:] || !strings.HasPrefix(rec.ID, "key_") || !rec.CreatedAt.Equal(t0) {
		t.Fatalf("%+v", rec)
	}
	for _, r := range s.byID {
		if strings.Contains(r.Hash+r.ID+r.Hint+r.Name, key) {
			t.Fatal("the store holds the plaintext key")
		}
	}
	got, err := m.Verify(ctx, key)
	if err != nil || got.ID != rec.ID || got.Subject != "org_1" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestVerifyRejectsBadKeysUniformly(t *testing.T) {
	m, _, now := newManager()
	ctx := context.Background()
	key, rec, _ := m.Create(ctx, CreateParams{ExpiresAt: t0.Add(time.Hour)})
	revoked, rrec, _ := m.Create(ctx, CreateParams{})
	_ = m.Revoke(ctx, rrec.ID)
	other := &Manager{Store: m.Store, Prefix: "fl_test_"}
	for name, k := range map[string]string{
		"empty": "", "no prefix": strings.TrimPrefix(key, "fl_live_"), "wrong prefix": "fl_test_" + key[8:],
		"unknown": "fl_live_" + strings.Repeat("A", 43), "truncated": key[:len(key)-1], "huge": "fl_live_" + strings.Repeat("a", 300),
		"revoked": revoked,
	} {
		if _, err := m.Verify(ctx, k); err != ErrInvalidKey {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := other.Verify(ctx, key); err != ErrInvalidKey {
		t.Errorf("other prefix: %v", err)
	}
	*now = t0.Add(2 * time.Hour)
	if _, err := m.Verify(ctx, key); err != ErrInvalidKey {
		t.Errorf("expired: %v", err)
	}
	_ = rec
}

func TestRevokeAndScopes(t *testing.T) {
	m, _, _ := newManager()
	ctx := context.Background()
	key, rec, _ := m.Create(ctx, CreateParams{Scopes: []string{"read:*", "write:orders"}})
	if _, err := m.Authorize(ctx, key, "read:orders", "read:users", "write:orders"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Authorize(ctx, key, "write:users"); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("%v", err)
	}
	if err := m.Revoke(ctx, rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, key); err != ErrInvalidKey {
		t.Fatalf("revoked key verified: %v", err)
	}
	if err := m.Revoke(ctx, "key_nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
}

func TestHasScope(t *testing.T) {
	r := Record{Scopes: []string{"orders:read", "admin:*"}}
	for scope, want := range map[string]bool{"orders:read": true, "orders:write": false, "admin:users": true, "admin:": true, "admin": false, "adminx:y": false} {
		if r.HasScope(scope) != want {
			t.Errorf("%s = %v", scope, !want)
		}
	}
	if !(Record{Scopes: []string{"*"}}).HasScope("anything") || (Record{}).HasScope("x") {
		t.Error("wildcard / empty")
	}
	if (Record{Scopes: []string{"read*"}}).HasScope("readwrite") {
		t.Error("a bare trailing * is not a wildcard without a colon")
	}
}

func TestMiddleware(t *testing.T) {
	m, _, _ := newManager()
	ctx := context.Background()
	key, _, _ := m.Create(ctx, CreateParams{Subject: "org_1", Scopes: []string{"orders:read"}})
	var got Record
	var have bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, have = FromContext(r.Context())
		w.WriteHeader(204)
	})
	call := func(h http.Handler, hdr, val string) int {
		got, have = Record{}, false
		req := httptest.NewRequest("GET", "/", nil)
		if hdr != "" {
			req.Header.Set(hdr, val)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	h := Middleware(m)(next)
	if c := call(h, "X-API-Key", key); c != 204 || got.Subject != "org_1" || !have {
		t.Fatalf("%d %+v", c, got)
	}
	if c := call(h, "Authorization", "Bearer "+key); c != 204 {
		t.Fatalf("%d", c)
	}
	if c := call(h, "", ""); c != 401 {
		t.Fatalf("%d", c)
	}
	if c := call(h, "X-API-Key", "fl_live_bogus"); c != 401 {
		t.Fatalf("%d", c)
	}
	if c := call(h, "Authorization", "Basic abc"); c != 401 {
		t.Fatalf("%d", c)
	}
	scoped := Middleware(m, RequireScopes("orders:read"))(next)
	if c := call(scoped, "X-API-Key", key); c != 204 {
		t.Fatalf("%d", c)
	}
	if c := call(Middleware(m, RequireScopes("orders:write"))(next), "X-API-Key", key); c != 403 {
		t.Fatalf("%d", c)
	}
	opt := Middleware(m, Optional())(next)
	if c := call(opt, "", ""); c != 204 || have {
		t.Fatalf("optional anon: %d", c)
	}
	if c := call(opt, "X-API-Key", "fl_live_bogus"); c != 401 {
		t.Fatalf("optional bad key: %d", c)
	}
	chain := Middleware(m)(RequireScope("orders:write")(next))
	if c := call(chain, "X-API-Key", key); c != 403 {
		t.Fatalf("RequireScope: %d", c)
	}
	if c := call(RequireScope("x")(next), "", ""); c != 401 {
		t.Fatalf("RequireScope without a key: %d", c)
	}
}

type brokenStore struct{ Store }

func (brokenStore) GetByHash(context.Context, string) (Record, error) {
	return Record{}, errors.New("db down")
}

func TestStoreFailureIsNotAnAuthFailure(t *testing.T) {
	m := &Manager{Store: brokenStore{NewMemoryStore()}}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-API-Key", "fl_live_whatever")
	Middleware(m)(http.NotFoundHandler()).ServeHTTP(rec, req)
	if rec.Code != 500 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestMemoryStoreCopiesAndConcurrency(t *testing.T) {
	m, s, _ := newManager()
	ctx := context.Background()
	scopes := []string{"a"}
	key, _, _ := m.Create(ctx, CreateParams{Scopes: scopes})
	scopes[0] = "mutated"
	r, _ := m.Verify(ctx, key)
	if r.Scopes[0] != "a" {
		t.Fatal("store aliases caller scopes")
	}
	r.Scopes[0] = "x"
	if r2, _ := m.Verify(ctx, key); r2.Scopes[0] != "a" {
		t.Fatal("store returns aliased scopes")
	}
	if err := s.Create(ctx, Record{ID: r.ID, Hash: "other"}); err == nil {
		t.Fatal("duplicate id accepted")
	}
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, _, _ := m.Create(ctx, CreateParams{})
			_, _ = m.Verify(ctx, k)
		}()
	}
	wg.Wait()
}
