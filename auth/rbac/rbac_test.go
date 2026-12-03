package rbac

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testPolicy(t *testing.T) *Policy {
	t.Helper()
	p, err := NewPolicy(
		Role{Name: "viewer", Permissions: []Permission{"invoice:read", "report:read"}},
		Role{Name: "editor", Permissions: []Permission{"invoice:write", "invoice:read"}, Inherits: []string{"viewer"}},
		Role{Name: "admin", Permissions: []Permission{"invoice:*", "user:*"}, Inherits: []string{"editor"}},
		Role{Name: "root", Permissions: []Permission{"*"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInheritanceAndWildcards(t *testing.T) {
	p := testPolicy(t)
	cases := []struct {
		roles []string
		perm  Permission
		want  bool
	}{
		{[]string{"viewer"}, "invoice:read", true},
		{[]string{"viewer"}, "invoice:write", false},
		{[]string{"editor"}, "report:read", true},
		{[]string{"editor"}, "invoice:delete", false},
		{[]string{"admin"}, "invoice:delete", true},
		{[]string{"admin"}, "report:read", true},
		{[]string{"admin"}, "user:ban", true},
		{[]string{"admin"}, "billing:read", false},
		{[]string{"root"}, "anything:at-all", true},
		{[]string{"viewer", "editor"}, "invoice:write", true},
		{[]string{"ghost"}, "invoice:read", false},
		{nil, "invoice:read", false},
		{[]string{"admin"}, "invoicex:read", false},
	}
	for _, tc := range cases {
		if got := p.Can(tc.roles, tc.perm); got != tc.want {
			t.Errorf("Can(%v, %s) = %v", tc.roles, tc.perm, got)
		}
	}
	if got := p.Permissions("editor"); strings.Join(permStrings(got), ",") != "invoice:read,invoice:write,report:read" {
		t.Fatalf("%v", got)
	}
	if p.Permissions("ghost") != nil || strings.Join(p.Roles(), ",") != "admin,editor,root,viewer" {
		t.Fatal("unknown role / role list")
	}
}

func permStrings(ps []Permission) []string {
	var out []string
	for _, p := range ps {
		out = append(out, string(p))
	}
	return out
}

func TestNewPolicyValidation(t *testing.T) {
	cases := map[string][]Role{
		"unnamed":    {{Name: " "}},
		"duplicate":  {{Name: "a"}, {Name: "a"}},
		"unknown":    {{Name: "a", Inherits: []string{"zzz"}}},
		"self cycle": {{Name: "a", Inherits: []string{"a"}}},
		"long cycle": {{Name: "a", Inherits: []string{"b"}}, {Name: "b", Inherits: []string{"c"}}, {Name: "c", Inherits: []string{"a"}}},
	}
	for name, roles := range cases {
		if _, err := NewPolicy(roles...); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := NewPolicy(Role{Name: "a"}, Role{Name: "b", Inherits: []string{"a"}}, Role{Name: "c", Inherits: []string{"a", "b"}}); err != nil {
		t.Fatalf("a diamond is not a cycle: %v", err)
	}
}

type post struct{ OwnerID string }

func ownerOnly(ctx context.Context, s Subject, action Permission, resource any) error {
	if pst, ok := resource.(post); ok && pst.OwnerID != s.ID && !strings.HasSuffix(string(action), ":read") {
		return errors.New("not the owner")
	}
	return nil
}

func TestResourcePolicyNarrowsOnly(t *testing.T) {
	p, _ := NewPolicy(Role{Name: "author", Permissions: []Permission{"post:read", "post:edit"}})
	p.RegisterResource("post", ownerOnly)
	ctx := context.Background()
	me := Subject{ID: "u1", Roles: []string{"author"}}
	if err := p.Authorize(ctx, me, "post:edit", post{OwnerID: "u1"}); err != nil {
		t.Fatal(err)
	}
	err := p.Authorize(ctx, me, "post:edit", post{OwnerID: "u2"})
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "not the owner") {
		t.Fatalf("%v", err)
	}
	if err := p.Authorize(ctx, me, "post:read", post{OwnerID: "u2"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Authorize(ctx, me, "post:edit", nil); err != nil {
		t.Fatalf("no resource, no resource policy: %v", err)
	}
	if err := p.Authorize(ctx, Subject{ID: "u3"}, "post:read", post{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a policy must not grant what the role lacks: %v", err)
	}
	p.RegisterResource("post", func(context.Context, Subject, Permission, any) error { return ErrForbidden })
	if err := p.Authorize(ctx, me, "post:read", post{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("%v", err)
	}
}

func TestRequireForTypedInputs(t *testing.T) {
	p := testPolicy(t)
	ctx := context.Background()
	err := p.Require(ctx, "invoice:read")
	var hs interface{ HTTPStatus() int }
	if !errors.Is(err, ErrUnauthenticated) || !errors.As(err, &hs) || hs.HTTPStatus() != 401 {
		t.Fatalf("%v", err)
	}
	ctx = WithSubject(ctx, Subject{ID: "u", Roles: []string{"viewer"}})
	if err := p.Require(ctx, "invoice:read"); err != nil {
		t.Fatal(err)
	}
	err = p.Require(ctx, "invoice:write")
	if !errors.Is(err, ErrForbidden) || !errors.As(err, &hs) || hs.HTTPStatus() != 403 {
		t.Fatalf("%v", err)
	}
	if s, ok := SubjectFrom(ctx); !ok || s.ID != "u" {
		t.Fatal("SubjectFrom")
	}
}

func TestMiddleware(t *testing.T) {
	p := testPolicy(t)
	h := p.Middleware("invoice:write")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	call := func(s *Subject) int {
		req := httptest.NewRequest("POST", "/", nil)
		if s != nil {
			req = req.WithContext(WithSubject(req.Context(), *s))
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := call(nil); c != 401 {
		t.Fatalf("%d", c)
	}
	if c := call(&Subject{Roles: []string{"viewer"}}); c != 403 {
		t.Fatalf("%d", c)
	}
	if c := call(&Subject{Roles: []string{"editor"}}); c != 204 {
		t.Fatalf("%d", c)
	}
}
