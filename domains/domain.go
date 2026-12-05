// Package domains serves customer-owned hosts attached at runtime: it
// normalizes what a tenant types, resolves request hosts to domains through
// a bounded cache, answers Caddy's on-demand TLS ask, verifies DNS ownership
// and routing, and steps each domain through its lifecycle.
//
// Persistence is the app's: implement Store (and Writer for jobs), or use
// memstore. The package depends on no other Fletch module.
package domains

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"strings"
	"time"
)

// State is where a domain is in its lifecycle.
type State string

// The lifecycle states. Requests are served for StateActive and
// StateDegraded; certificates may be issued for those and StateVerified.
const (
	StatePendingDNS State = "pending_dns"
	StateVerified   State = "verified"
	StateActive     State = "active"
	StateDegraded   State = "degraded"
	StateSuspended  State = "suspended"
)

var (
	// ErrNotFound is returned by Store.Lookup for an unknown host.
	ErrNotFound = errors.New("domains: not found")
	// ErrInvalidHost is returned for input that is not a claimable host name.
	ErrInvalidHost = errors.New("domains: invalid host")
	// ErrInvalidState is returned by a Lifecycle step called on a domain in
	// a state that step does not leave.
	ErrInvalidState = errors.New("domains: invalid state transition")
)

// Domain is a host attached to a tenant.
type Domain struct {
	// Host is the normalized A-label, as Normalize returns it.
	Host     string
	TenantID string
	State    State
	// Apex reports whether Host is a registrable domain (its eTLD+1), which
	// cannot carry a CNAME.
	Apex bool
	// Token is the ownership token the tenant publishes in DNS.
	Token       string
	CreatedAt   time.Time
	VerifiedAt  time.Time
	CheckedAt   time.Time
	DegradedAt  time.Time
	Failures    int
	LastProblem string
}

// Serving reports whether requests for the domain are served.
func (d Domain) Serving() bool { return d.State == StateActive || d.State == StateDegraded }

// Issuable reports whether a certificate may be issued for the domain.
func (d Domain) Issuable() bool { return d.State == StateVerified || d.Serving() }

// Store looks domains up by normalized host.
type Store interface {
	// Lookup returns the domain for host, or ErrNotFound.
	Lookup(ctx context.Context, host string) (Domain, error)
}

// Writer saves a domain, inserting or replacing the row for its Host. Jobs
// that verify domains need it; request serving does not.
type Writer interface {
	Save(ctx context.Context, d Domain) error
}

var tokenEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateToken returns a new ownership token: 128 random bits as
// lower-case base32 without padding.
func GenerateToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return strings.ToLower(tokenEncoding.EncodeToString(b[:])), nil
}
