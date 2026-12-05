package redis_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/authtest"
	"github.com/fletchhq/fletch/auth/redis"
)

func TestConformance(t *testing.T) {
	authtest.RunSessions(t, func(t *testing.T, now func() time.Time) auth.SessionStore {
		t.Helper()

		mr := miniredis.RunT(t)
		s := redis.New(redis.Addr(mr.Addr()), redis.Clock(now))
		t.Cleanup(func() { s.Close() })
		return s
	})
}

func TestUserSessions(t *testing.T) {
	authtest.RunUserSessions(t, func(t *testing.T, now func() time.Time) auth.UserSessionStore {
		t.Helper()

		mr := miniredis.RunT(t)
		s := redis.New(redis.Addr(mr.Addr()), redis.Clock(now))
		t.Cleanup(func() { s.Close() })
		return s
	})
}

func TestSessionToucher(t *testing.T) {
	authtest.RunSessionToucher(t, func(t *testing.T, now func() time.Time) auth.SessionStore {
		t.Helper()

		mr := miniredis.RunT(t)
		s := redis.New(redis.Addr(mr.Addr()), redis.Clock(now))
		t.Cleanup(func() { s.Close() })
		return s
	})
}

func TestTouchKeepsTTLAndIndex(t *testing.T) {
	mr := miniredis.RunT(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := redis.New(redis.Addr(mr.Addr()), redis.Prefix("p:"), redis.Clock(func() time.Time { return now }))
	defer s.Close()
	ctx := context.Background()
	if err := s.Save(ctx, auth.Session{ID: "a", Subject: "u", ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Touch(ctx, "a", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := mr.TTL("p:session:a"); got != time.Hour {
		t.Fatalf("ttl = %v", got)
	}
	if score, _ := mr.ZScore("p:user:u", "a"); int64(score) != now.Add(time.Hour).UnixMilli() {
		t.Fatalf("index score = %v", score)
	}
}

func TestServerSideTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := redis.New(redis.Addr(mr.Addr()), redis.Prefix("p:"), redis.Clock(func() time.Time { return now }))
	defer s.Close()
	ctx := context.Background()
	if err := s.Save(ctx, auth.Session{ID: "a", Subject: "u", ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := mr.TTL("p:session:a"); got != time.Hour {
		t.Fatalf("ttl = %v", got)
	}
	mr.FastForward(time.Hour)
	if mr.Exists("p:session:a") {
		t.Fatal("session survived ttl")
	}
	if err := s.Save(ctx, auth.Session{ID: "old", Subject: "u", ExpiresAt: now.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	if mr.Exists("p:session:old") {
		t.Fatal("already expired session stored")
	}
	if err := s.Save(ctx, auth.Session{ID: "n", Subject: "u"}); err != nil {
		t.Fatal(err)
	}
	if mr.TTL("p:session:n") != 0 {
		t.Fatal("no-expiry session has ttl")
	}
}

func TestDeleteForUserCleansIndex(t *testing.T) {
	mr := miniredis.RunT(t)
	s := redis.New(redis.Addr(mr.Addr()), redis.Prefix("p:"))
	defer s.Close()
	ctx := context.Background()
	for _, x := range []auth.Session{{ID: "a", Subject: "u1"}, {ID: "b", Subject: "u1"}, {ID: "c", Subject: "u2"}} {
		if err := s.Save(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteForUser(ctx, "u1"); err != nil {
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
	if mr.Exists("p:user:u1") {
		t.Fatal("index key left behind")
	}
	if err := s.DeleteForUser(ctx, "nobody"); err != nil {
		t.Fatal(err)
	}
}

func TestIndexFollowsSessionLifecycle(t *testing.T) {
	mr := miniredis.RunT(t)
	s := redis.New(redis.Addr(mr.Addr()), redis.Prefix("p:"))
	defer s.Close()
	ctx := context.Background()
	_ = s.Save(ctx, auth.Session{ID: "a", Subject: "u1"})
	_ = s.Save(ctx, auth.Session{ID: "a", Subject: "u2"})
	if m, _ := mr.ZMembers("p:user:u1"); len(m) != 0 {
		t.Fatalf("stale index: %v", m)
	}
	if err := s.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if mr.Exists("p:user:u2") {
		t.Fatal("index not cleaned on Delete")
	}
}

func TestDescribeRedactsCredentials(t *testing.T) {
	s := redis.New(redis.URL("redis://user:hunter2@cache.example:6380/4"))
	defer s.Close()
	d := s.Describe()
	if d.Provider != "auth.redis" || d.Settings["addr"] != "cache.example:6380" || d.Settings["db"] != "4" {
		t.Fatalf("%+v", d)
	}
	if d.Settings["password"] != auth.Redacted {
		t.Fatalf("password = %q", d.Settings["password"])
	}
	for k, v := range d.Settings {
		if strings.Contains(v, "hunter2") || strings.Contains(k, "hunter2") {
			t.Fatalf("leak in %s=%s", k, v)
		}
	}
	d2 := redis.New(redis.Addr("h:1"), redis.Password("pw")).Describe()
	if d2.Settings["password"] != auth.Redacted {
		t.Fatalf("%+v", d2)
	}
}

func TestInvalidURLDoesNotLeak(t *testing.T) {
	s := redis.New(redis.URL("redis://user:hunter2@host:notaport"))
	defer s.Close()
	_, err := s.Load(context.Background(), "x")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
}

func TestURLAuthAndDB(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireUserAuth("u", "pw")
	s := redis.New(redis.URL("redis://u:pw@" + mr.Addr() + "/2"))
	defer s.Close()
	ctx := context.Background()
	if err := s.Save(ctx, auth.Session{ID: "a", Subject: "u"}); err != nil {
		t.Fatal(err)
	}
	if !mr.DB(2).Exists("fletch:session:a") {
		t.Fatal("not stored in db 2")
	}
	bad := redis.New(redis.Addr(mr.Addr()), redis.Username("u"), redis.Password("nope"))
	defer bad.Close()
	if err := bad.Save(ctx, auth.Session{ID: "a", Subject: "u"}); err == nil {
		t.Fatal("wrong password accepted")
	}
}

func TestNewDoesNoIO(t *testing.T) {
	start := time.Now()
	s := redis.New(redis.Addr("127.0.0.1:1"))
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("constructor blocked")
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := s.Load(ctx, "x"); err == nil || errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestDeleteForUserSpareReusedExpiredID(t *testing.T) {
	mr := miniredis.RunT(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := redis.New(redis.Addr(mr.Addr()), redis.Prefix("p:"), redis.Clock(func() time.Time { return now }))
	defer s.Close()
	ctx := context.Background()
	if err := s.Save(ctx, auth.Session{ID: "x", Subject: "A", ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	mr.FastForward(time.Minute)
	now = now.Add(time.Minute)
	if mr.Exists("p:session:x") {
		t.Fatal("session survived ttl")
	}
	if err := s.Save(ctx, auth.Session{ID: "x", Subject: "B", ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteForUser(ctx, "A"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(ctx, "x")
	if err != nil || got.Subject != "B" {
		t.Fatalf("B's session = %+v, %v", got, err)
	}
	if mr.Exists("p:user:A") {
		t.Fatal("A's index left behind")
	}
	if m, _ := mr.ZMembers("p:user:B"); len(m) != 1 || m[0] != "x" {
		t.Fatalf("B's index = %v", m)
	}
}

func TestSavePrunesExpiredIndexEntries(t *testing.T) {
	mr := miniredis.RunT(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := redis.New(redis.Addr(mr.Addr()), redis.Prefix("p:"), redis.Clock(func() time.Time { return now }))
	defer s.Close()
	ctx := context.Background()
	if err := s.Save(ctx, auth.Session{ID: "old", Subject: "A", ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	mr.FastForward(time.Minute)
	now = now.Add(time.Minute)
	if err := s.Save(ctx, auth.Session{ID: "new", Subject: "A", ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	m, _ := mr.ZMembers("p:user:A")
	if len(m) != 1 || m[0] != "new" {
		t.Fatalf("index = %v, want only [new]", m)
	}
	if ttl := mr.TTL("p:user:A"); ttl != time.Hour {
		t.Fatalf("index ttl = %v, want %v", ttl, time.Hour)
	}
	if err := s.Save(ctx, auth.Session{ID: "forever", Subject: "A"}); err != nil {
		t.Fatal(err)
	}
	if mr.TTL("p:user:A") != 0 {
		t.Fatal("index with a non-expiring session must not expire")
	}
}

func TestSubMillisecondTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 200*int(time.Microsecond), time.UTC)
	s := redis.New(redis.Addr(mr.Addr()), redis.Prefix("p:"), redis.Clock(func() time.Time { return now }))
	defer s.Close()
	ctx := context.Background()
	sess := auth.Session{ID: "a", Subject: "u", ExpiresAt: now.Add(500 * time.Microsecond)}
	if err := s.Save(ctx, sess); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := s.Load(ctx, "a")
	if err != nil || got.ID != "a" {
		t.Fatalf("load = %+v, %v", got, err)
	}
}
