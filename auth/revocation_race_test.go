package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/authtest"
)

func TestMemorySessionToucher(t *testing.T) {
	authtest.RunSessionToucher(t, func(_ *testing.T, now func() time.Time) auth.SessionStore {
		return auth.MemorySessions(auth.WithClock(now))
	})
}

func TestMemorySessionPruner(t *testing.T) {
	authtest.RunSessionPruner(t, func(_ *testing.T, now func() time.Time) auth.SessionStore {
		return auth.MemorySessions(auth.WithClock(now))
	})
}

// logoutAfterLoad deletes each session right after Load returns it, the
// interleaving of a Logout that lands between AuthenticateSession's Load and
// its sliding-expiry write.
type logoutAfterLoad struct {
	auth.SessionStore
	armed bool
}

func (s *logoutAfterLoad) Load(ctx context.Context, id string) (auth.Session, error) {
	sess, err := s.SessionStore.Load(ctx, id)
	if err == nil && s.armed {
		s.armed = false
		_ = s.SessionStore.Delete(ctx, id)
	}
	return sess, err
}

func (s *logoutAfterLoad) Touch(ctx context.Context, id string, exp time.Time) error {
	return s.SessionStore.(auth.SessionToucher).Touch(ctx, id, exp)
}

func TestSlidingExpiryDoesNotResurrectRevokedSession(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	store := &logoutAfterLoad{SessionStore: auth.MemorySessions(auth.WithClock(clk.now))}
	c, err := auth.NewSessionCookie(store, secret, auth.WithCookieClock(clk.now), auth.WithIdleTimeout(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	r := loginReq(t, c, "u")
	clk.add(5 * time.Minute)
	store.armed = true
	if _, err := c.Authenticate(r); err != auth.ErrUnauthenticated {
		t.Fatalf("request racing a logout err = %v, want ErrUnauthenticated", err)
	}
	if _, err := c.Authenticate(r); err != auth.ErrUnauthenticated {
		t.Fatalf("revoked session was written back: err = %v", err)
	}
}

func TestMemorySessionsSweepExpiredOnSave(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	store := auth.MemorySessions(auth.WithClock(clk.now))
	ctx := context.Background()
	for _, id := range []string{"a", "b", "c"} {
		if err := store.Save(ctx, auth.Session{ID: id, Subject: "u", ExpiresAt: clk.now().Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	clk.add(2 * time.Minute)
	if err := store.Save(ctx, auth.Session{ID: "live", Subject: "u"}); err != nil {
		t.Fatal(err)
	}
	if n, err := store.(auth.SessionPruner).Prune(ctx, clk.now()); err != nil || n != 0 {
		t.Fatalf("expired sessions left after a Save sweep: Prune = %d, %v", n, err)
	}
}

func TestMemorySessionManager(t *testing.T) {
	authtest.RunSessionManager(t, func(_ *testing.T, now func() time.Time) auth.SessionStore {
		return auth.MemorySessions(auth.WithClock(now))
	})
}
