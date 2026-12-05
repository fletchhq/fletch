package domains

import (
	"context"
	"fmt"
	"time"
)

// Lifecycle holds the thresholds of the domain state machine:
//
//	pending_dns --(owned && routed)--> verified
//	verified    --(HTTPS probe ok)---> active
//	active      --(FailureThreshold consecutive failed rechecks)--> degraded
//	degraded    --(routed)-----------> active
//	degraded    --(DegradedGrace)----> suspended
//	suspended   --(owned && routed)--> verified
//	pending_dns --(PendingExpiry)----> expired: delete the row
//
// Ownership is checked only when a domain is claimed or re-claimed
// (pending_dns and suspended); rechecks of active and degraded domains
// look at routing only. The zero value uses the defaults.
type Lifecycle struct {
	// FailureThreshold is how many consecutive failed rechecks move an
	// active domain to degraded. Default 3.
	FailureThreshold int
	// DegradedGrace is how long a domain stays degraded before it is
	// suspended. Default 7 days.
	DegradedGrace time.Duration
	// PendingExpiry is how long a domain may stay pending_dns before it
	// expires. Default 14 days.
	PendingExpiry time.Duration
}

// Outcome is the result of one Lifecycle step.
type Outcome struct {
	// Domain is the domain after the step; save it.
	Domain Domain
	// Changed reports whether the state changed; publish the change so
	// resolvers invalidate their caches.
	Changed bool
	// Expired reports that a pending_dns domain passed PendingExpiry; delete
	// it instead of saving it.
	Expired bool
}

// Checker is what Advance needs from a Verifier.
type Checker interface {
	Verify(ctx context.Context, d Domain) Result
	ProbeHTTPS(ctx context.Context, host string) error
}

var _ Checker = (*Verifier)(nil)

func (l Lifecycle) threshold() int {
	if l.FailureThreshold > 0 {
		return l.FailureThreshold
	}
	return 3
}

func (l Lifecycle) grace() time.Duration {
	if l.DegradedGrace > 0 {
		return l.DegradedGrace
	}
	return 7 * 24 * time.Hour
}

func (l Lifecycle) expiry() time.Duration {
	if l.PendingExpiry > 0 {
		return l.PendingExpiry
	}
	return 14 * 24 * time.Hour
}

func invalid(step string, d Domain) error {
	return fmt.Errorf("%w: %s on %s domain %s", ErrInvalidState, step, d.State, d.Host)
}

func firstProblem(r Result) string {
	if len(r.Problems) == 0 {
		return ""
	}
	return r.Problems[0].Code
}

// Claimed applies a Verify result to a pending_dns or suspended domain: it
// becomes verified when it is owned and routed. A pending_dns domain that
// is not, and is older than PendingExpiry, is reported Expired.
func (l Lifecycle) Claimed(d Domain, r Result, now time.Time) (Outcome, error) {
	if d.State != StatePendingDNS && d.State != StateSuspended {
		return Outcome{Domain: d}, invalid("claim", d)
	}
	d.CheckedAt = now
	if r.Owned && r.Routed {
		d.State, d.VerifiedAt = StateVerified, now
		d.Failures, d.DegradedAt, d.LastProblem = 0, time.Time{}, ""
		return Outcome{Domain: d, Changed: true}, nil
	}
	d.LastProblem = firstProblem(r)
	expired := d.State == StatePendingDNS && !d.CreatedAt.IsZero() && now.Sub(d.CreatedAt) >= l.expiry()
	return Outcome{Domain: d, Expired: expired}, nil
}

// HTTPSReady applies an HTTPS probe result to a verified domain: it becomes
// active when probeErr is nil.
func (l Lifecycle) HTTPSReady(d Domain, probeErr error, now time.Time) (Outcome, error) {
	if d.State != StateVerified {
		return Outcome{Domain: d}, invalid("https probe", d)
	}
	d.CheckedAt = now
	if probeErr != nil {
		d.LastProblem = "https_not_ready"
		return Outcome{Domain: d}, nil
	}
	d.State, d.LastProblem = StateActive, ""
	return Outcome{Domain: d, Changed: true}, nil
}

// Rechecked applies a periodic routing check to an active or degraded
// domain. Only r.Routed counts.
func (l Lifecycle) Rechecked(d Domain, r Result, now time.Time) (Outcome, error) {
	if d.State != StateActive && d.State != StateDegraded {
		return Outcome{Domain: d}, invalid("recheck", d)
	}
	from := d.State
	d.CheckedAt = now
	if r.Routed {
		d.State, d.Failures, d.DegradedAt, d.LastProblem = StateActive, 0, time.Time{}, ""
		return Outcome{Domain: d, Changed: d.State != from}, nil
	}
	d.Failures++
	d.LastProblem = firstProblem(r)
	switch {
	case d.State == StateActive && d.Failures >= l.threshold():
		d.State, d.DegradedAt = StateDegraded, now
	case d.State == StateDegraded && !d.DegradedAt.IsZero() && now.Sub(d.DegradedAt) >= l.grace():
		d.State = StateSuspended
	}
	return Outcome{Domain: d, Changed: d.State != from}, nil
}

// Advance runs the check d's state calls for and applies it: Verify for
// pending_dns and suspended, ProbeHTTPS for verified, a routing Verify for
// active and degraded.
func (l Lifecycle) Advance(ctx context.Context, c Checker, d Domain, now time.Time) (Outcome, error) {
	switch d.State {
	case StatePendingDNS, StateSuspended:
		return l.Claimed(d, c.Verify(ctx, d), now)
	case StateVerified:
		return l.HTTPSReady(d, c.ProbeHTTPS(ctx, d.Host), now)
	case StateActive, StateDegraded:
		return l.Rechecked(d, c.Verify(ctx, d), now)
	}
	return Outcome{Domain: d}, invalid("advance", d)
}
