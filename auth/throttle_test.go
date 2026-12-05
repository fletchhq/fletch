package auth_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
)

func newThrottle(t *testing.T, clk *testClock, opts ...auth.ThrottleOption) *auth.LoginThrottle {
	t.Helper()
	th, err := auth.NewLoginThrottle(append([]auth.ThrottleOption{auth.WithThrottleClock(clk.now)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return th
}

func fail(t *testing.T, th *auth.LoginThrottle, email, ip string, n int) {
	t.Helper()
	for range n {
		if err := th.RecordFailure(context.Background(), email, ip); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLoginThrottleBlocksAfterMaxAttempts(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	th := newThrottle(t, clk, auth.WithMaxAttempts(3), auth.WithWindow(10*time.Minute), auth.WithLockout(30*time.Minute))

	fail(t, th, "Ann@Example.com", "198.51.100.1", 2)
	if wait, err := th.Allow(ctx, "ann@example.com", "198.51.100.1"); err != nil || wait != 0 {
		t.Fatalf("below the limit: %v, %v", wait, err)
	}
	clk.add(time.Minute)
	fail(t, th, "  ANN@example.COM ", "198.51.100.1", 1)
	wait, err := th.Allow(ctx, "ann@example.com", "198.51.100.1")
	if !errors.Is(err, auth.ErrTooManyAttempts) || wait != 30*time.Minute {
		t.Fatalf("at the limit: wait %v, err %v; want 30m ErrTooManyAttempts", wait, err)
	}

	clk.add(29 * time.Minute)
	if wait, err := th.Allow(ctx, "ann@example.com", "198.51.100.1"); !errors.Is(err, auth.ErrTooManyAttempts) || wait != time.Minute {
		t.Fatalf("lockout outlasts the window: wait %v, err %v", wait, err)
	}
	clk.add(time.Minute)
	if _, err := th.Allow(ctx, "ann@example.com", "198.51.100.1"); err != nil {
		t.Fatalf("after the lockout: %v", err)
	}
	fail(t, th, "ann@example.com", "198.51.100.1", 1)
	if _, err := th.Allow(ctx, "ann@example.com", "198.51.100.1"); err != nil {
		t.Fatalf("a failure after the lockout starts a new count: %v", err)
	}
}

func TestLoginThrottleWindowExpires(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	th := newThrottle(t, clk, auth.WithMaxAttempts(2), auth.WithWindow(time.Minute))
	fail(t, th, "a@x.io", "ip", 1)
	clk.add(time.Minute)
	fail(t, th, "a@x.io", "ip", 1)
	if _, err := th.Allow(ctx, "a@x.io", "ip"); err != nil {
		t.Fatalf("failures in two windows added up: %v", err)
	}
}

func TestLoginThrottleIsolatesEmailsAndIPs(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	th := newThrottle(t, clk, auth.WithMaxAttempts(2))
	fail(t, th, "victim@x.io", "203.0.113.9", 2)
	if _, err := th.Allow(ctx, "victim@x.io", "203.0.113.9"); !errors.Is(err, auth.ErrTooManyAttempts) {
		t.Fatalf("attacker pair not blocked: %v", err)
	}
	if _, err := th.Allow(ctx, "victim@x.io", "198.51.100.1"); err != nil {
		t.Fatalf("the user is locked out from their own IP: %v", err)
	}
	if _, err := th.Allow(ctx, "other@x.io", "203.0.113.9"); err != nil {
		t.Fatalf("another email from the attacker IP is blocked without WithIPLimit: %v", err)
	}
}

func TestLoginThrottleIPLimitCatchesStuffing(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	th := newThrottle(t, clk, auth.WithMaxAttempts(5), auth.WithIPLimit(4))
	for i := range 4 {
		fail(t, th, fmt.Sprintf("user%d@x.io", i), "203.0.113.9", 1)
	}
	if _, err := th.Allow(ctx, "fresh@x.io", "203.0.113.9"); !errors.Is(err, auth.ErrTooManyAttempts) {
		t.Fatalf("stuffing across emails not blocked: %v", err)
	}
	if err := th.Reset(ctx, "user0@x.io", "203.0.113.9"); err != nil {
		t.Fatal(err)
	}
	if _, err := th.Allow(ctx, "fresh@x.io", "203.0.113.9"); !errors.Is(err, auth.ErrTooManyAttempts) {
		t.Fatalf("one successful login reset the per-IP count: %v", err)
	}
	if _, err := th.Allow(ctx, "fresh@x.io", "198.51.100.1"); err != nil {
		t.Fatalf("other IP blocked: %v", err)
	}
}

func TestLoginThrottleResetOnSuccess(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	th := newThrottle(t, clk, auth.WithMaxAttempts(2))
	fail(t, th, "a@x.io", "ip", 2)
	if err := th.Reset(ctx, " A@X.io", "ip"); err != nil {
		t.Fatal(err)
	}
	if _, err := th.Allow(ctx, "a@x.io", "ip"); err != nil {
		t.Fatalf("after Reset: %v", err)
	}
	fail(t, th, "a@x.io", "ip", 1)
	if _, err := th.Allow(ctx, "a@x.io", "ip"); err != nil {
		t.Fatalf("Reset left failures behind: %v", err)
	}
}

func TestNewLoginThrottleRejectsBadOptions(t *testing.T) {
	for _, opt := range []auth.ThrottleOption{auth.WithMaxAttempts(0), auth.WithWindow(0), auth.WithIPLimit(-1), auth.WithLockout(-time.Second)} {
		if _, err := auth.NewLoginThrottle(opt); err == nil {
			t.Fatal("bad option accepted")
		}
	}
}

func TestMemoryThrottleStoreIsBounded(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	s := auth.NewMemoryThrottleStore(3)
	for range 5 {
		if _, _, err := s.AddFailure(ctx, "locked", now, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 10 {
		if _, _, err := s.AddFailure(ctx, fmt.Sprint("k", i), now, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	for i := range 10 {
		if c, _, _ := s.Failures(ctx, fmt.Sprint("k", i), now); c > 0 {
			n++
		}
	}
	if n > 2 {
		t.Fatalf("%d one-failure keys kept, cap is 3 keys", n)
	}
	if c, _, _ := s.Failures(ctx, "locked", now); c != 5 {
		t.Fatalf("the key with the most failures was evicted: %d", c)
	}
}

func TestLoginThrottleConcurrent(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	th := newThrottle(t, clk, auth.WithMaxAttempts(50), auth.WithIPLimit(1000))
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 50 {
				email := fmt.Sprintf("u%d@x.io", i%5)
				_, _ = th.Allow(ctx, email, fmt.Sprint("ip", g%2))
				_ = th.RecordFailure(ctx, email, fmt.Sprint("ip", g%2))
				if i%10 == 0 {
					_ = th.Reset(ctx, email, fmt.Sprint("ip", g%2))
				}
			}
		})
	}
	wg.Wait()
	if _, err := th.Allow(ctx, "new@x.io", "ip0"); err != nil {
		t.Fatalf("200 failures from ip0 tripped a 1000 IP limit: %v", err)
	}
}
