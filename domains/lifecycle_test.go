package domains

import (
	"context"
	"errors"
	"testing"
	"time"
)

var (
	t0      = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pass    = Result{Owned: true, Routed: true}
	unowned = Result{Routed: true, Problems: []Problem{{Code: ProblemTXTMissing}}}
	broken  = Result{Owned: true, Problems: []Problem{{Code: ProblemAMismatch}}}
	day     = 24 * time.Hour
)

func TestClaimed(t *testing.T) {
	var l Lifecycle
	pending := Domain{Host: "shop.brand.com", State: StatePendingDNS, CreatedAt: t0, LastProblem: "x"}

	out, err := l.Claimed(pending, pass, t0.Add(time.Hour))
	if err != nil || !out.Changed || out.Expired || out.Domain.State != StateVerified || !out.Domain.VerifiedAt.Equal(t0.Add(time.Hour)) || out.Domain.LastProblem != "" {
		t.Errorf("owned and routed: %+v, %v", out, err)
	}
	for name, r := range map[string]Result{"unowned": unowned, "unrouted": broken} {
		out, err := l.Claimed(pending, r, t0.Add(time.Hour))
		if err != nil || out.Changed || out.Expired || out.Domain.State != StatePendingDNS || out.Domain.LastProblem != r.Problems[0].Code || !out.Domain.CheckedAt.Equal(t0.Add(time.Hour)) {
			t.Errorf("%s: %+v, %v", name, out, err)
		}
	}
	if out, _ := l.Claimed(pending, broken, t0.Add(14*day-time.Second)); out.Expired {
		t.Error("expired before 14 days")
	}
	if out, _ := l.Claimed(pending, broken, t0.Add(14*day)); !out.Expired || out.Changed {
		t.Errorf("14 days: %+v", out)
	}
	if out, _ := l.Claimed(pending, pass, t0.Add(20*day)); out.Expired || out.Domain.State != StateVerified {
		t.Errorf("verified late still verifies: %+v", out)
	}
	if out, _ := (Lifecycle{PendingExpiry: time.Hour}).Claimed(pending, broken, t0.Add(time.Hour)); !out.Expired {
		t.Error("custom PendingExpiry ignored")
	}

	suspended := Domain{Host: "shop.brand.com", State: StateSuspended, CreatedAt: t0, Failures: 40, DegradedAt: t0}
	if out, _ := l.Claimed(suspended, unowned, t0.Add(90*day)); out.Changed || out.Expired || out.Domain.State != StateSuspended {
		t.Errorf("suspended re-claim needs ownership: %+v", out)
	}
	out, _ = l.Claimed(suspended, pass, t0.Add(90*day))
	if out.Domain.State != StateVerified || !out.Changed || out.Domain.Failures != 0 || !out.Domain.DegradedAt.IsZero() {
		t.Errorf("suspended re-verify: %+v", out)
	}

	for _, st := range []State{StateVerified, StateActive, StateDegraded} {
		if _, err := l.Claimed(Domain{State: st}, pass, t0); !errors.Is(err, ErrInvalidState) {
			t.Errorf("Claimed on %s: %v", st, err)
		}
	}
}

func TestHTTPSReady(t *testing.T) {
	var l Lifecycle
	v := Domain{Host: "shop.brand.com", State: StateVerified}
	if out, err := l.HTTPSReady(v, errors.New("x509"), t0); err != nil || out.Changed || out.Domain.State != StateVerified || out.Domain.LastProblem == "" {
		t.Errorf("probe failed: %+v, %v", out, err)
	}
	if out, err := l.HTTPSReady(v, nil, t0); err != nil || !out.Changed || out.Domain.State != StateActive {
		t.Errorf("probe ok: %+v, %v", out, err)
	}
	if _, err := l.HTTPSReady(Domain{State: StatePendingDNS}, nil, t0); !errors.Is(err, ErrInvalidState) {
		t.Errorf("pending: %v", err)
	}
}

func TestRechecked(t *testing.T) {
	var l Lifecycle
	d := Domain{Host: "shop.brand.com", State: StateActive}
	now := t0
	step := func(r Result) Outcome {
		t.Helper()
		now = now.Add(6 * time.Hour)
		out, err := l.Rechecked(d, r, now)
		if err != nil {
			t.Fatal(err)
		}
		d = out.Domain
		return out
	}

	if out := step(unowned); out.Changed || d.State != StateActive || d.Failures != 0 {
		t.Fatalf("recheck ignores ownership: %+v", out)
	}
	step(broken)
	step(broken)
	if d.State != StateActive || d.Failures != 2 {
		t.Fatalf("two failures: %+v", d)
	}
	step(pass)
	if d.Failures != 0 {
		t.Fatalf("success resets failures: %+v", d)
	}
	step(broken)
	step(broken)
	out := step(broken)
	if !out.Changed || d.State != StateDegraded || !d.DegradedAt.Equal(now) || d.LastProblem != ProblemAMismatch {
		t.Fatalf("third failure degrades: %+v", out)
	}

	if out := step(pass); !out.Changed || d.State != StateActive || !d.DegradedAt.IsZero() || d.Failures != 0 {
		t.Fatalf("recovery: %+v", out)
	}

	step(broken)
	step(broken)
	step(broken)
	degradedAt := d.DegradedAt
	for now.Add(6*time.Hour).Sub(degradedAt) < 7*day {
		if out := step(broken); out.Changed || d.State != StateDegraded {
			t.Fatalf("degraded inside grace at %v: %+v", now.Sub(degradedAt), out)
		}
	}
	if out := step(broken); !out.Changed || d.State != StateSuspended {
		t.Fatalf("grace elapsed: %+v", out)
	}
	if _, err := l.Rechecked(d, pass, now); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("recheck on suspended: %v", err)
	}

	short := Lifecycle{FailureThreshold: 1, DegradedGrace: time.Hour}
	out, _ = short.Rechecked(Domain{State: StateActive}, broken, t0)
	if out.Domain.State != StateDegraded {
		t.Fatalf("FailureThreshold 1: %+v", out)
	}
	out, _ = short.Rechecked(out.Domain, broken, t0.Add(time.Hour))
	if out.Domain.State != StateSuspended {
		t.Fatalf("DegradedGrace 1h: %+v", out)
	}
}

type fakeChecker struct {
	res      Result
	probe    error
	verified []string
	probed   []string
}

func (f *fakeChecker) Verify(_ context.Context, d Domain) Result {
	f.verified = append(f.verified, d.Host)
	return f.res
}

func (f *fakeChecker) ProbeHTTPS(_ context.Context, h string) error {
	f.probed = append(f.probed, h)
	return f.probe
}

func TestAdvanceWalksTheMachine(t *testing.T) {
	var l Lifecycle
	c := &fakeChecker{res: pass}
	d := Domain{Host: "shop.brand.com", State: StatePendingDNS, CreatedAt: t0}
	var states []State
	for range 3 {
		out, err := l.Advance(t.Context(), c, d, t0)
		if err != nil {
			t.Fatal(err)
		}
		d = out.Domain
		states = append(states, d.State)
	}
	if want := []State{StateVerified, StateActive, StateActive}; len(states) != 3 || states[0] != want[0] || states[1] != want[1] || states[2] != want[2] {
		t.Fatalf("states = %v", states)
	}
	if len(c.probed) != 1 || len(c.verified) != 2 {
		t.Fatalf("verify calls %v, probe calls %v", c.verified, c.probed)
	}
	if _, err := l.Advance(t.Context(), c, Domain{State: "bogus"}, t0); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("unknown state: %v", err)
	}
}
