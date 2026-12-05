// Package authtest is the conformance suite every auth.SessionStore must pass.
package authtest

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
)

var sensitive = regexp.MustCompile(`(?i)secret|password|passwd|token|credential|api.?key|access.?key|private`)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// RunSessions exercises a store from newStore, which must use the given clock
// for expiry.
func RunSessions(t *testing.T, newStore func(*testing.T, func() time.Time) auth.SessionStore) {
	t.Helper()

	ctx := context.Background()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T) (auth.SessionStore, *clock) {
		t.Helper()

		clk := &clock{t: start}
		return newStore(t, clk.Now), clk
	}

	t.Run("SaveLoad", func(t *testing.T) {
		s, _ := setup(t)
		if _, err := s.Load(ctx, "nope"); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
		in := auth.Session{ID: "a", Subject: "user-1", Data: map[string]string{"k": "v"}, ExpiresAt: start.Add(time.Hour)}
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
		got, err := s.Load(ctx, "a")
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != "a" || got.Subject != "user-1" || got.Data["k"] != "v" || !got.ExpiresAt.Equal(in.ExpiresAt) {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("NoExpiryAndNoData", func(t *testing.T) {
		s, clk := setup(t)
		if err := s.Save(ctx, auth.Session{ID: "a", Subject: "u"}); err != nil {
			t.Fatal(err)
		}
		clk.Advance(1000 * time.Hour)
		got, err := s.Load(ctx, "a")
		if err != nil || got.Subject != "u" || !got.ExpiresAt.IsZero() {
			t.Fatalf("got %+v err %v", got, err)
		}
	})

	t.Run("Overwrite", func(t *testing.T) {
		s, _ := setup(t)
		_ = s.Save(ctx, auth.Session{ID: "a", Subject: "one", Data: map[string]string{"x": "1"}})
		_ = s.Save(ctx, auth.Session{ID: "a", Subject: "two"})
		got, err := s.Load(ctx, "a")
		if err != nil || got.Subject != "two" || len(got.Data) != 0 {
			t.Fatalf("got %+v err %v", got, err)
		}
	})

	t.Run("Expiry", func(t *testing.T) {
		s, clk := setup(t)
		_ = s.Save(ctx, auth.Session{ID: "a", Subject: "u", ExpiresAt: start.Add(time.Minute)})
		clk.Advance(59 * time.Second)
		if _, err := s.Load(ctx, "a"); err != nil {
			t.Fatalf("expired early: %v", err)
		}
		clk.Advance(time.Second)
		if _, err := s.Load(ctx, "a"); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("Delete", func(t *testing.T) {
		s, _ := setup(t)
		_ = s.Save(ctx, auth.Session{ID: "a", Subject: "u"})
		if err := s.Delete(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Load(ctx, "a"); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
		if err := s.Delete(ctx, "a"); err != nil {
			t.Fatalf("deleting missing id: %v", err)
		}
	})

	t.Run("LoadedDataIsACopy", func(t *testing.T) {
		s, _ := setup(t)
		_ = s.Save(ctx, auth.Session{ID: "a", Subject: "u", Data: map[string]string{"k": "v"}})
		got, _ := s.Load(ctx, "a")
		got.Data["k"] = "changed"
		again, _ := s.Load(ctx, "a")
		if again.Data["k"] != "v" {
			t.Fatal("Load exposes stored map")
		}
	})

	t.Run("Concurrent", func(t *testing.T) {
		s, _ := setup(t)
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := fmt.Sprintf("s%d", i%3)
				for range 10 {
					if err := s.Save(ctx, auth.Session{ID: id, Subject: "u"}); err != nil {
						errs <- err
						return
					}
					if _, err := s.Load(ctx, id); err != nil && !errors.Is(err, auth.ErrNotFound) {
						errs <- err
						return
					}
					if err := s.Delete(ctx, id); err != nil {
						errs <- err
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})

	t.Run("DescribeRedaction", func(t *testing.T) {
		s, _ := setup(t)
		d := s.Describe()
		if d.Provider == "" {
			t.Fatal("empty provider")
		}
		for k, v := range d.Settings {
			if sensitive.MatchString(k) && v != auth.Redacted && v != "" {
				t.Errorf("setting %q leaks %q", k, v)
			}
		}
	})
}

// RunUserSessions exercises the UserSessionStore methods of a store from
// newStore, which must use the given clock for expiry.
func RunUserSessions(t *testing.T, newStore func(*testing.T, func() time.Time) auth.UserSessionStore) {
	t.Helper()

	ctx := context.Background()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T) (auth.UserSessionStore, *clock) {
		t.Helper()

		clk := &clock{t: start}
		return newStore(t, clk.Now), clk
	}

	t.Run("ListByUser", func(t *testing.T) {
		s, clk := setup(t)
		for _, x := range []auth.Session{
			{ID: "b", Subject: "u1", Data: map[string]string{"ua": "firefox"}, ExpiresAt: start.Add(2 * time.Hour)},
			{ID: "a", Subject: "u1", ExpiresAt: start.Add(time.Hour)},
			{ID: "n", Subject: "u1"},
			{ID: "x", Subject: "u1", ExpiresAt: start.Add(time.Minute)},
			{ID: "c", Subject: "u2", ExpiresAt: start.Add(time.Hour)},
		} {
			if err := s.Save(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		clk.Advance(2 * time.Minute)
		got, err := s.ListByUser(ctx, "u1")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, g := range got {
			ids = append(ids, g.ID)
		}
		if fmt.Sprint(ids) != "[a b n]" {
			t.Fatalf("ids = %v, want [a b n] (expired x dropped, soonest first, no expiry last)", ids)
		}
		if got[1].Data["ua"] != "firefox" || !got[1].ExpiresAt.Equal(start.Add(2*time.Hour)) {
			t.Fatalf("got %+v", got[1])
		}
		if none, err := s.ListByUser(ctx, "nobody"); err != nil || len(none) != 0 {
			t.Fatalf("none = %v %v", none, err)
		}
	})

	t.Run("DeleteByUser", func(t *testing.T) {
		s, _ := setup(t)
		for _, x := range []auth.Session{{ID: "a", Subject: "u1"}, {ID: "b", Subject: "u1"}, {ID: "c", Subject: "u2"}} {
			if err := s.Save(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.DeleteByUser(ctx, "u1"); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"a", "b"} {
			if _, err := s.Load(ctx, id); !errors.Is(err, auth.ErrNotFound) {
				t.Fatalf("%s: %v", id, err)
			}
		}
		if _, err := s.Load(ctx, "c"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteByUser(ctx, "nobody"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("SubjectChange", func(t *testing.T) {
		s, _ := setup(t)
		_ = s.Save(ctx, auth.Session{ID: "a", Subject: "u1"})
		_ = s.Save(ctx, auth.Session{ID: "a", Subject: "u2"})
		if got, _ := s.ListByUser(ctx, "u1"); len(got) != 0 {
			t.Fatalf("u1 = %v", got)
		}
		if got, _ := s.ListByUser(ctx, "u2"); len(got) != 1 {
			t.Fatalf("u2 = %v", got)
		}
	})
}

// RunSessionToucher exercises the Touch method of a store from newStore,
// which must use the given clock for expiry.
func RunSessionToucher(t *testing.T, newStore func(*testing.T, func() time.Time) auth.SessionStore) {
	t.Helper()

	ctx := context.Background()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T) (auth.SessionStore, auth.SessionToucher, *clock) {
		t.Helper()

		clk := &clock{t: start}
		s := newStore(t, clk.Now)
		tc, ok := s.(auth.SessionToucher)
		if !ok {
			t.Fatalf("%T does not implement auth.SessionToucher", s)
		}
		return s, tc, clk
	}

	t.Run("ExtendsExisting", func(t *testing.T) {
		s, tc, _ := setup(t)
		in := auth.Session{ID: "a", Subject: "u", Data: map[string]string{"k": "v"}, ExpiresAt: start.Add(time.Minute)}
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
		if err := tc.Touch(ctx, "a", start.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		got, err := s.Load(ctx, "a")
		if err != nil || !got.ExpiresAt.Equal(start.Add(time.Hour)) || got.Subject != "u" || got.Data["k"] != "v" {
			t.Fatalf("got %+v, %v", got, err)
		}
	})

	t.Run("NeverRecreatesDeleted", func(t *testing.T) {
		s, tc, _ := setup(t)
		if err := s.Save(ctx, auth.Session{ID: "a", Subject: "u", ExpiresAt: start.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		if err := tc.Touch(ctx, "a", start.Add(time.Hour)); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("Touch after Delete err = %v, want ErrNotFound", err)
		}
		if _, err := s.Load(ctx, "a"); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("deleted session came back: %v", err)
		}
		if err := tc.Touch(ctx, "never", start.Add(time.Hour)); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("Touch of unknown id err = %v", err)
		}
	})

	t.Run("ExpiredIsNotFound", func(t *testing.T) {
		s, tc, clk := setup(t)
		if err := s.Save(ctx, auth.Session{ID: "a", Subject: "u", ExpiresAt: start.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		clk.Advance(time.Minute)
		if err := tc.Touch(ctx, "a", clk.Now().Add(time.Hour)); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("Touch of expired err = %v", err)
		}
		if _, err := s.Load(ctx, "a"); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("expired session revived: %v", err)
		}
	})
}

// RunSessionPruner exercises the Prune method of a store from newStore,
// which must use the given clock for expiry.
func RunSessionPruner(t *testing.T, newStore func(*testing.T, func() time.Time) auth.SessionStore) {
	t.Helper()

	ctx := context.Background()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newStore(t, (&clock{t: start}).Now)
	p, ok := s.(auth.SessionPruner)
	if !ok {
		t.Fatalf("%T does not implement auth.SessionPruner", s)
	}
	for _, x := range []auth.Session{
		{ID: "old1", Subject: "u", ExpiresAt: start.Add(time.Minute)},
		{ID: "old2", Subject: "u", ExpiresAt: start.Add(2 * time.Minute)},
		{ID: "live", Subject: "u", ExpiresAt: start.Add(time.Hour)},
		{ID: "forever", Subject: "u"},
	} {
		if err := s.Save(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	n, err := p.Prune(ctx, start.Add(2*time.Minute))
	if err != nil || n != 2 {
		t.Fatalf("Prune = %d, %v; want 2", n, err)
	}
	for _, id := range []string{"live", "forever"} {
		if _, err := s.Load(ctx, id); err != nil {
			t.Fatalf("%s pruned: %v", id, err)
		}
	}
	for _, id := range []string{"old1", "old2"} {
		if _, err := s.Load(ctx, id); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("%s survived Prune: %v", id, err)
		}
	}
	if n, err := p.Prune(ctx, start.Add(2*time.Minute)); err != nil || n != 0 {
		t.Fatalf("second Prune = %d, %v", n, err)
	}
}

// RunSessionManager exercises the SessionManager methods, and the session
// metadata fields, of a store from newStore, which must use the given clock
// for expiry.
func RunSessionManager(t *testing.T, newStore func(*testing.T, func() time.Time) auth.SessionStore) {
	t.Helper()

	ctx := context.Background()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T) (auth.SessionManager, *clock) {
		t.Helper()

		clk := &clock{t: start}
		s := newStore(t, clk.Now)
		sm, ok := s.(auth.SessionManager)
		if !ok {
			t.Fatalf("%T does not implement auth.SessionManager", s)
		}
		return sm, clk
	}

	t.Run("Metadata", func(t *testing.T) {
		s, _ := setup(t)
		in := auth.Session{
			ID: "a", Subject: "u", ExpiresAt: start.Add(time.Hour), CreatedAt: start.Add(-time.Minute),
			LastSeenAt: start, IP: "203.0.113.7", UserAgent: "Mozilla/5.0 (X11)",
			ImpersonatorID: "admin", ImpersonatorSessionID: "parked",
		}
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
		for _, load := range []func() (auth.Session, error){
			func() (auth.Session, error) { return s.Load(ctx, "a") },
			func() (auth.Session, error) {
				list, err := s.ListByUser(ctx, "u")
				if err != nil || len(list) != 1 {
					return auth.Session{}, fmt.Errorf("list = %v, %v", list, err)
				}
				return list[0], nil
			},
		} {
			got, err := load()
			if err != nil {
				t.Fatal(err)
			}
			if !got.CreatedAt.Equal(in.CreatedAt) || !got.LastSeenAt.Equal(in.LastSeenAt) || got.IP != in.IP ||
				got.UserAgent != in.UserAgent || got.ImpersonatorID != "admin" || got.ImpersonatorSessionID != "parked" {
				t.Fatalf("got %+v, want the metadata of %+v", got, in)
			}
		}
	})

	t.Run("TouchActivity", func(t *testing.T) {
		s, clk := setup(t)
		in := auth.Session{ID: "a", Subject: "u", Data: map[string]string{"k": "v"}, ExpiresAt: start.Add(time.Hour), IP: "198.51.100.1", UserAgent: "ua"}
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
		clk.Advance(5 * time.Minute)
		if err := s.TouchActivity(ctx, "a", auth.SessionActivity{LastSeenAt: clk.Now()}); err != nil {
			t.Fatal(err)
		}
		got, err := s.Load(ctx, "a")
		if err != nil || !got.LastSeenAt.Equal(clk.Now()) || got.IP != "198.51.100.1" || !got.ExpiresAt.Equal(in.ExpiresAt) || got.Data["k"] != "v" || got.UserAgent != "ua" {
			t.Fatalf("seen only: got %+v, %v", got, err)
		}
		if err := s.TouchActivity(ctx, "a", auth.SessionActivity{LastSeenAt: clk.Now(), IP: "198.51.100.2", ExpiresAt: start.Add(2 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		got, err = s.Load(ctx, "a")
		if err != nil || got.IP != "198.51.100.2" || !got.ExpiresAt.Equal(start.Add(2*time.Hour)) {
			t.Fatalf("ip and expiry: got %+v, %v", got, err)
		}
		if err := s.Delete(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		if err := s.TouchActivity(ctx, "a", auth.SessionActivity{LastSeenAt: clk.Now()}); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("TouchActivity after Delete err = %v, want ErrNotFound", err)
		}
		if _, err := s.Load(ctx, "a"); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("deleted session came back: %v", err)
		}
		if err := s.Save(ctx, auth.Session{ID: "e", Subject: "u", ExpiresAt: clk.Now().Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
		clk.Advance(time.Second)
		if err := s.TouchActivity(ctx, "e", auth.SessionActivity{LastSeenAt: clk.Now(), ExpiresAt: clk.Now().Add(time.Hour)}); !errors.Is(err, auth.ErrNotFound) {
			t.Fatalf("TouchActivity of expired err = %v, want ErrNotFound", err)
		}
	})

	t.Run("RevokeOthers", func(t *testing.T) {
		s, _ := setup(t)
		for _, x := range []auth.Session{
			{ID: "keep", Subject: "u1"}, {ID: "b", Subject: "u1"}, {ID: "a", Subject: "u1"},
			{ID: "other", Subject: "u2"},
		} {
			if err := s.Save(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		ids, err := s.RevokeOthers(ctx, "u1", "keep")
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(ids) != "[a b]" {
			t.Fatalf("revoked = %v, want [a b]", ids)
		}
		for id, want := range map[string]bool{"keep": true, "a": false, "b": false, "other": true} {
			_, err := s.Load(ctx, id)
			if got := err == nil; got != want {
				t.Fatalf("%s present = %v, want %v (err %v)", id, got, want, err)
			}
		}
		if ids, err := s.RevokeOthers(ctx, "u1", "keep"); err != nil || len(ids) != 0 {
			t.Fatalf("second RevokeOthers = %v, %v", ids, err)
		}
		if ids, err := s.RevokeOthers(ctx, "u2", ""); err != nil || fmt.Sprint(ids) != "[other]" {
			t.Fatalf("RevokeOthers without a kept session = %v, %v", ids, err)
		}
	})
}
