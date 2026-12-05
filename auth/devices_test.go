package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fletchhq/fletch/auth"
)

// userOnlyStore hides the SessionManager methods of a store, like auth/redis.
type userOnlyStore struct{ auth.UserSessionStore }

func deviceLogin(t *testing.T, c *auth.SessionCookie, subject, ip, ua string) *http.Request {
	t.Helper()
	login := httptest.NewRequest("POST", "/login", nil)
	login.RemoteAddr, login.Header["User-Agent"] = ip+":4000", []string{ua}
	rec := httptest.NewRecorder()
	if err := c.Login(rec, login, subject, nil); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = ip + ":4001"
	r.AddCookie(rec.Result().Cookies()[0])
	return r
}

// inContext returns r's context after SessionMiddleware, as a handler sees it.
func inContext(t *testing.T, c *auth.SessionCookie, r *http.Request) context.Context {
	t.Helper()
	var ctx context.Context
	auth.SessionMiddleware(c)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })).
		ServeHTTP(httptest.NewRecorder(), r)
	return ctx
}

func TestSessionMetadataAndLastSeen(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	store := auth.MemorySessions(auth.WithClock(clk.now))
	c, err := auth.NewSessionCookie(store, secret, auth.WithCookieClock(clk.now))
	if err != nil {
		t.Fatal(err)
	}
	long := "a" + strings.Repeat("é", 400)
	r := deviceLogin(t, c, "u", "198.51.100.4", long)
	s, err := c.AuthenticateSession(r)
	if err != nil {
		t.Fatal(err)
	}
	if s.IP != "198.51.100.4" || !s.CreatedAt.Equal(clk.now()) || !s.LastSeenAt.Equal(clk.now()) {
		t.Fatalf("login metadata = %+v", s)
	}
	if len(s.UserAgent) != 511 || !strings.HasPrefix(long, s.UserAgent) || !utf8.ValidString(s.UserAgent) {
		t.Fatalf("user agent not cut to 512 bytes of valid UTF-8: %d bytes", len(s.UserAgent))
	}

	clk.add(30 * time.Second)
	if s, _ = c.AuthenticateSession(r); !s.LastSeenAt.Equal(clk.now().Add(-30 * time.Second)) {
		t.Fatalf("LastSeenAt written twice within a minute: %v", s.LastSeenAt)
	}
	clk.add(time.Minute)
	r.RemoteAddr = "203.0.113.5:1"
	if _, err := c.AuthenticateSession(r); err != nil {
		t.Fatal(err)
	}
	stored, _ := store.Load(context.Background(), s.ID)
	if !stored.LastSeenAt.Equal(clk.now()) || stored.IP != "203.0.113.5" || stored.UserAgent != s.UserAgent {
		t.Fatalf("after activity: %+v", stored)
	}
}

func TestListAndRevokeSessions(t *testing.T) {
	for name, wrap := range map[string]func(auth.SessionStore) auth.SessionStore{
		"SessionManager":   func(s auth.SessionStore) auth.SessionStore { return s },
		"UserSessionStore": func(s auth.SessionStore) auth.SessionStore { return userOnlyStore{s.(auth.UserSessionStore)} },
	} {
		t.Run(name, func(t *testing.T) {
			var rev revocations
			c, err := auth.NewSessionCookie(wrap(auth.MemorySessions()), secret, auth.WithOnSessionRevoked(rev.add))
			if err != nil {
				t.Fatal(err)
			}
			laptop := deviceLogin(t, c, "u", "198.51.100.1", "laptop")
			phone := deviceLogin(t, c, "u", "198.51.100.2", "phone")
			tablet := deviceLogin(t, c, "u", "198.51.100.3", "tablet")
			other := deviceLogin(t, c, "someone-else", "198.51.100.9", "x")

			ctx := inContext(t, c, laptop)
			list, err := c.ListSessions(ctx, "u")
			if err != nil || len(list) != 3 {
				t.Fatalf("list = %+v, %v", list, err)
			}
			var current []string
			for _, s := range list {
				if s.Current {
					current = append(current, s.UserAgent)
				}
				if len(s.Handle) != 32 || s.IP == "" {
					t.Fatalf("info = %+v", s)
				}
			}
			if !slices.Equal(current, []string{"laptop"}) {
				t.Fatalf("current = %v", current)
			}

			var phoneHandle string
			for _, s := range list {
				if s.UserAgent == "phone" {
					phoneHandle = s.Handle
				}
			}
			if err := c.RevokeSession(ctx, "someone-else", phoneHandle); !errors.Is(err, auth.ErrNotFound) {
				t.Fatalf("revoked another user's session by handle: %v", err)
			}
			if err := c.RevokeSession(ctx, "u", phoneHandle); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Authenticate(phone); !errors.Is(err, auth.ErrUnauthenticated) {
				t.Fatalf("revoked phone still signed in: %v", err)
			}

			cur, _ := auth.SessionFromContext(ctx)
			if err := c.RevokeOthers(ctx, "u", cur.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Authenticate(laptop); err != nil {
				t.Fatalf("RevokeOthers ended the kept session: %v", err)
			}
			if _, err := c.Authenticate(tablet); !errors.Is(err, auth.ErrUnauthenticated) {
				t.Fatalf("tablet survived RevokeOthers: %v", err)
			}
			if _, err := c.Authenticate(other); err != nil {
				t.Fatalf("RevokeOthers touched another user: %v", err)
			}
			if got := rev.list(); len(got) != 2 || slices.Contains(got, cur.ID) {
				t.Fatalf("revocations reported = %v", got)
			}
		})
	}
}

func TestListSessionsHidesImpersonatorDetails(t *testing.T) {
	f := newImpFixture(t)
	admin := f.login(t, "admin")
	rec := httptest.NewRecorder()
	if err := f.im.Start(rec, admin, "cust-9", ""); err != nil {
		t.Fatal(err)
	}
	list, err := f.c.ListSessions(context.Background(), "cust-9")
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if !list[0].Impersonated || list[0].IP != "" || list[0].UserAgent != "" || list[0].Current {
		t.Fatalf("impersonation session info = %+v", list[0])
	}
}
