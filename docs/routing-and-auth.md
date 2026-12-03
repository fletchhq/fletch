# Routing and auth

`fletch/router` is a radix router that works on its own with `net/http`. A Fletch app registers routes in `app/routes.go` through `fletch.WithRoutes`.

## Routes

```go
fletch.WithRoutes(func(r *router.Router) {
	r.Handle(http.MethodGet, "/", home, router.WithName("home"))
	v1 := r.Group("/api/v1", auth.RequireUser)
	router.GetJSON(v1, "tasks.list", "/boards/{id}/tasks", api.ListTasks)
})
```

- Patterns start with `/`. A `{param}` fills a whole segment: `/users/{id}`, not `/u{id}`.
- Route names are unique. Duplicate names or method + path pairs panic at startup.
- `fletch check --json` finds these statically: W0101 duplicate name, W0102 duplicate method and path, W0103 invalid pattern.

## Typed inputs

Typed routes (`GetJSON`, `PostJSON`, `PutJSON`, `PatchJSON`, `DeleteJSON`, `GetText`, `PostText`, `GetHTML`) take a handler `func(*router.Ctx, *In) (Out, error)`. `In` must implement `router.Input`: `Bind` and `Authorize`.

```go
type ListTasks struct {
	BoardID int64 `path:"id"`
	Page    int   `query:"page" validate:"min=1"`
}

func (in *ListTasks) Authorize(ctx context.Context) error {
	return policy.CanViewBoard(ctx, in.BoardID)
}
```

- Tags: `path`, `query`, `form`, `json`, `validate`.
- `fletch gen` writes the `Bind` method into `<file>_bind.go` (no reflection at run time).
- A route anyone may call embeds `fletch.Public` (`router.Public` without the meta-module).
- `Authorize` returning an error answers 403; a `*router.StatusError` picks the status.

## Auth checks

`fletch check --json` reports:

- W0201: a struct with binding tags or a `Bind` method has no `Authorize` and does not embed `fletch.Public`.
- W0207 (warning): `Authorize` only returns nil. Embed `fletch.Public` to say so on purpose.

## Sessions and users

- `auth.SessionMiddleware(authenticator)` puts the caller's subject in the context; `auth.User(ctx)` reads it.
- `auth.RequireUser` answers 401 without one.
- Sessions default to an in-memory store, or `auth.DBSessions(db)` when the app has a database.
- `auth.NewPasswordHasher()` hashes passwords with Argon2id.
- `auth.UserSessionStore` is an optional extension of `auth.SessionStore` (`ListByUser`, `DeleteByUser`). `MemorySessions`, `DBSessions`, and `auth/redis` implement it; check with a type assertion. `SessionCookie.RevokeUser` uses it to sign a user out of every device.
- `fletch.WithClock(now)` gives the same clock to the default session store, the session cookie (`SessionCookie`), and the default Quiver queue. A store or queue you build yourself needs the same clock (`auth.WithClock`, `auth.WithCookieClock`, `quiver.WithClock`).

## Sealed tokens

`auth/seal` makes AES-256-GCM tokens for invite, unsubscribe, and reset links. Unlike `auth/signedurl`, the payload is encrypted, not just signed.

```go
s, _ := seal.New(key) // 32 bytes; seal.WithPreviousKeys(old) for rotation
tok, _ := s.Seal("invite", Invite{Org: 7}, 72*time.Hour)
err := s.Open("invite", tok, &inv) // seal.ErrInvalidToken, seal.ErrExpired
```

The purpose is authenticated, so a token sealed for `"invite"` fails to open as `"unsubscribe"` with `ErrInvalidToken`. `SealBytes` and `OpenBytes` skip the JSON step. `seal.WithClock` sets a test clock.
