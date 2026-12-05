// Package rbac is role-based access control: roles hold permissions, roles
// inherit from other roles, and optional per-resource policies decide
// ownership-style rules ("editors may edit their own posts"). It depends only
// on the standard library.
package rbac

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

var (
	// ErrUnauthenticated means there is no subject in the context.
	ErrUnauthenticated = errors.New("rbac: unauthenticated")
	// ErrForbidden means the subject may not do this.
	ErrForbidden = errors.New("rbac: forbidden")
)

// HTTPStatus lets a router answer these errors: 401 and 403.
func (e rbacError) HTTPStatus() int { return e.status }

type rbacError struct {
	error
	status int
}

func (e rbacError) Unwrap() error { return e.error }

func forbidden(format string, args ...any) error {
	return rbacError{fmt.Errorf("%w: %s", ErrForbidden, fmt.Sprintf(format, args...)), http.StatusForbidden}
}

// Permission names an action, usually "resource:verb" such as "invoice:read".
// "*" grants everything and "invoice:*" grants every verb on invoice.
type Permission string

// Role is a named set of permissions that may inherit other roles.
type Role struct {
	Name        string
	Permissions []Permission
	// Inherits names roles whose permissions this role also has.
	Inherits []string
}

// Policy is a set of roles with resolved inheritance.
type Policy struct {
	roles    map[string]Role
	resolved map[string][]Permission
	resource map[string]PolicyFunc
	observer DecisionObserver
}

// DecisionObserver sees every decision Authorize, Require, and RequireOn
// make, for a dev dashboard or an audit trail. Its method uses only
// standard library types, so an implementation need not import rbac.
// subject is the subject's ID ("" when there is none), action the
// permission, resource the resource kind and Go type ("" without one), and
// reason why access was denied. It runs on the caller's goroutine and must
// not block.
type DecisionObserver interface {
	ObserveDecision(ctx context.Context, subject, action, resource string, allowed bool, reason string)
}

// Observe sets the observer that sees every decision. Call it before the
// policy is used.
func (p *Policy) Observe(o DecisionObserver) { p.observer = o }

func (p *Policy) decided(ctx context.Context, s Subject, perm Permission, resource any, err error) error {
	if p.observer == nil {
		return err
	}
	res := ""
	if resource != nil {
		res = kindOf(perm) + " " + fmt.Sprintf("%T", resource)
	}
	reason := ""
	if err != nil {
		reason = err.Error()
	}
	p.observer.ObserveDecision(ctx, s.ID, string(perm), res, err == nil, reason)
	return err
}

// NewPolicy checks the roles and resolves inheritance. It fails on an empty or
// duplicate role name, an unknown parent, or an inheritance cycle.
func NewPolicy(roles ...Role) (*Policy, error) {
	p := &Policy{roles: map[string]Role{}, resolved: map[string][]Permission{}, resource: map[string]PolicyFunc{}}
	for _, r := range roles {
		if strings.TrimSpace(r.Name) == "" {
			return nil, errors.New("rbac: role needs a name")
		}
		if _, dup := p.roles[r.Name]; dup {
			return nil, fmt.Errorf("rbac: duplicate role %q", r.Name)
		}
		p.roles[r.Name] = r
	}
	for name, r := range p.roles {
		for _, parent := range r.Inherits {
			if _, ok := p.roles[parent]; !ok {
				return nil, fmt.Errorf("rbac: role %q inherits unknown role %q", name, parent)
			}
		}
	}
	for name := range p.roles {
		perms, err := p.resolve(name, nil)
		if err != nil {
			return nil, err
		}
		p.resolved[name] = perms
	}
	return p, nil
}

func (p *Policy) resolve(name string, path []string) ([]Permission, error) {
	for _, seen := range path {
		if seen == name {
			return nil, fmt.Errorf("rbac: inheritance cycle: %s", strings.Join(append(path, name), " -> "))
		}
	}
	set := map[Permission]bool{}
	r := p.roles[name]
	for _, perm := range r.Permissions {
		set[perm] = true
	}
	for _, parent := range r.Inherits {
		perms, err := p.resolve(parent, append(path, name))
		if err != nil {
			return nil, err
		}
		for _, perm := range perms {
			set[perm] = true
		}
	}
	out := make([]Permission, 0, len(set))
	for perm := range set {
		out = append(out, perm)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// Permissions returns every permission the role has, directly or inherited,
// in sorted order, or nil for an unknown role.
func (p *Policy) Permissions(role string) []Permission {
	return append([]Permission(nil), p.resolved[role]...)
}

// Roles returns the role names in sorted order.
func (p *Policy) Roles() []string {
	out := make([]string, 0, len(p.roles))
	for n := range p.roles {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func grants(have, want Permission) bool {
	if have == "*" || have == want {
		return true
	}
	if prefix, ok := strings.CutSuffix(string(have), "*"); ok && strings.HasSuffix(prefix, ":") {
		return strings.HasPrefix(string(want), prefix)
	}
	return false
}

// Can reports whether any of the roles has the permission. Unknown roles
// grant nothing.
func (p *Policy) Can(roles []string, perm Permission) bool {
	for _, r := range roles {
		for _, have := range p.resolved[r] {
			if grants(have, perm) {
				return true
			}
		}
	}
	return false
}

// Subject is who is acting.
type Subject struct {
	ID    string
	Roles []string
	// Attrs are extra facts for resource policies, such as a tenant ID.
	Attrs map[string]any
}

// PolicyFunc decides whether subject may perform action on resource. It runs
// after the role check passed, and can only narrow access: return nil to
// allow, or an error (use ErrForbidden) to deny.
type PolicyFunc func(ctx context.Context, s Subject, action Permission, resource any) error

// RegisterResource sets the PolicyFunc for a resource kind. The kind is the
// part of the permission before the colon: "invoice" for "invoice:read".
func (p *Policy) RegisterResource(kind string, f PolicyFunc) { p.resource[kind] = f }

func kindOf(perm Permission) string {
	k, _, _ := strings.Cut(string(perm), ":")
	return k
}

// Authorize checks that the subject's roles have the permission and, when the
// resource kind has a policy and resource is not nil, that the policy allows
// it. It returns an error wrapping ErrForbidden otherwise.
func (p *Policy) Authorize(ctx context.Context, s Subject, perm Permission, resource any) error {
	return p.decided(ctx, s, perm, resource, p.authorize(ctx, s, perm, resource))
}

func (p *Policy) authorize(ctx context.Context, s Subject, perm Permission, resource any) error {
	if !p.Can(s.Roles, perm) {
		return forbidden("%s", perm)
	}
	if f := p.resource[kindOf(perm)]; f != nil && resource != nil {
		if err := f(ctx, s, perm, resource); err != nil {
			if errors.Is(err, ErrForbidden) {
				return err
			}
			return forbidden("%s: %v", perm, err)
		}
	}
	return nil
}

type subjectKey struct{}

// WithSubject returns a context that carries the acting subject.
func WithSubject(ctx context.Context, s Subject) context.Context {
	return context.WithValue(ctx, subjectKey{}, s)
}

// SubjectFrom returns the subject WithSubject stored.
func SubjectFrom(ctx context.Context) (Subject, bool) {
	s, ok := ctx.Value(subjectKey{}).(Subject)
	return s, ok
}

// Require is for typed route inputs: call it from an input's Authorize
// method. It reads the subject from ctx and checks the permission, returning
// ErrUnauthenticated or an error wrapping ErrForbidden.
func (p *Policy) Require(ctx context.Context, perm Permission) error {
	return p.RequireOn(ctx, perm, nil)
}

// RequireOn is Require with a resource for the resource policy.
func (p *Policy) RequireOn(ctx context.Context, perm Permission, resource any) error {
	s, ok := SubjectFrom(ctx)
	if !ok {
		return p.decided(ctx, s, perm, resource, rbacError{ErrUnauthenticated, http.StatusUnauthorized})
	}
	return p.Authorize(ctx, s, perm, resource)
}

// Middleware returns HTTP middleware that requires perm: 401 without a
// subject in the request context (set it with WithSubject in earlier
// middleware), 403 when the roles lack the permission.
func (p *Policy) Middleware(perm Permission) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch err := p.Require(r.Context(), perm); {
			case err == nil:
				next.ServeHTTP(w, r)
			case errors.Is(err, ErrUnauthenticated):
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			default:
				http.Error(w, "forbidden", http.StatusForbidden)
			}
		})
	}
}
