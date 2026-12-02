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
	ctx := context.Background()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T) (auth.SessionStore, *clock) {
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
	ctx := context.Background()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T) (auth.UserSessionStore, *clock) {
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
