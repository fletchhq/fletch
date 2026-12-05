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

- Patterns start with `/`. On a group, `""` and `"/"` are allowed: `r.Group("/admin")` with `""` serves `/admin`, with `"/"` serves `/admin/`. On the root router `""` is invalid (W0103). A `{param}` starts a segment: `/users/{id}`, not `/u{id}`.
- A static suffix may follow it in the same segment: `/rt/o/{token}.gif` gives `token` without `.gif`.
- `{name:regexp}` adds a constraint, compiled at registration: `/exports/{id:[0-9]+}`. A segment that does not match falls through to the other routes, and to 404 when none matches. The constraint must match the whole segment.
- A trailing `{path...}` captures the rest of the path.
- At one position the router tries a suffix (longest first), then a constraint, then a plain parameter, then a catch-all; static segments always win.
- `r.URL("pixel", "token", "abc")` builds `/rt/o/abc.gif`; a value that breaks the constraint is an error.
- Route names are unique. Duplicate names or method + path pairs panic at startup.
- `fletch check --json` finds these statically: W0101 duplicate name, W0102 duplicate method and path, W0103 invalid pattern. A group made with a prefix that is not a string literal (`r.Group(prefix)`) has an unknown prefix, so `check` skips the duplicate-path test and accepts `""` on it.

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
- A struct or slice type with a `//fletch:json` comment gets an `AppendJSON(dst []byte) []byte` method in the package's `fletch_json.go`. Its output is byte-for-byte what `json.Marshal` returns; JSON routes returning the type use it instead of `encoding/json`. Any `router.JSONAppender` is used the same way unless the type has its own `MarshalJSON` or `MarshalText`.
- Routes registered on `r.Inline()` are marked as never blocking. Under `fletch.WithFastServer()` they run on httpengine's event loops. Use it only for handlers that answer from memory; anything that touches a database, the network, or a lock stays on `r`.
- A route anyone may call embeds `fletch.Public` (`router.Public` without the meta-module).
- `Authorize` returning an error answers 403; a `*router.StatusError` picks the status.
- `form` and `query` tags take a `trim` option for string fields: `form:"email,trim"` trims spaces before `validate` runs.
- Typed routes also handle Precognition validate-only requests (`Precognition: true`, optional `Precognition-Validate-Only`) automatically: auth, middleware, binding, and validation run as usual, and Fletch returns `204 No Content` or `422 Unprocessable Entity` before the handler executes. See [Precognition validate-only requests](forms-and-uploads.md#precognition-validate-only-requests) for response headers, plain `http.Handler` helpers, and `ServeFast` behavior.

### Embedded mixins and shared fields

An input may get `Authorize` and its fields from embedded structs, of its own package or another:

```go
// package web
type SignedIn struct{}

func (SignedIn) Authorize(ctx context.Context) error { return NeedUser(ctx) }

type ContactFields struct {
	First string `form:"first,trim" validate:"required"`
	Email string `form:"email" validate:"required"`
}

// package contacts
type EditContact struct {
	web.SignedIn
	web.ContactFields
	ID int64 `path:"id"`
}
```

- `Authorize` promoted from an embedded type (or an embedded `fletch.Public`, at any depth) makes the struct an input. `fletch gen` writes `Bind` on the outer struct, so a mixin's own `Bind` never stands in for it.
- Fields promoted from embedded structs bind like the input's own, including through unexported embedded structs, nested embeddings, and embedded pointers, which are allocated when nil.
- Go's promotion rules apply: a field hides a deeper field with the same Go name, and two fields with one name at the same depth bind neither. A field also hides a deeper field with the same `path`, `query`, or `form` name, so an input overrides one field of a shared struct by declaring its own.
- A field promoted through an embedded pointer to an unexported type cannot be allocated and is an error.
- A `path` tag still needs the `{name}` in the route pattern, so keep `path` fields on the input, not in a struct that routes without that parameter share.

### File uploads

A `form` field of type `*multipart.FileHeader` takes the first file uploaded under that name, and `[]*multipart.FileHeader` takes all of them:

```go
type UploadPhoto struct {
	web.SignedIn
	router.FormErrors
	Caption string                  `form:"caption"`
	Photo   *multipart.FileHeader   `form:"photo" validate:"required"`
	Extras  []*multipart.FileHeader `form:"extra" validate:"max=4"`
}

func (UploadPhoto) MaxFormBytes() int64 { return 5 << 20 }
```

- The form body, files included, is limited to 1 MiB. An input with `MaxFormBytes() int64` (`router.FormLimiter`) raises the limit for its route (zero or less keeps 1 MiB); parts past 32 MiB go to temporary files. A body over the limit is a bind error.
- No file leaves the field nil. `validate:"required"` reports a missing file; `min` and `max` count the files of a slice.
- A request that is not `multipart/form-data` binds its other form fields and leaves file fields nil.
- `c.FormFile(name)` and `c.FormFiles(name)` read uploads in a hand-written `Bind` after `c.ParseForm` or `c.ParseFormLimit`.

## Errors

A typed route's handler or `Authorize` may return any error. The status is chosen in this order:

1. a `*router.StatusError` (its `Message` is shown);
2. mappers set with `router.WithErrorMapper(fn)` or `router.MapError(target, status)`, in order;
3. an error with `HTTPStatus() int`;
4. an error with `NotFound() bool` that returns true, or `sql.ErrNoRows`: 404;
5. otherwise 500 from a handler, 403 from `Authorize`, 400 from `Bind`.

Wrapped errors match. Only a `StatusError` or bind error message reaches the client; other errors show the status text, so map domain errors once instead of wrapping them in every handler:

```go
app := fletch.New(
	fletch.WithRouterOptions(
		router.MapError(tasks.ErrForbidden, http.StatusForbidden),
		router.MapError(tasks.ErrConflict, http.StatusConflict),
		router.WithErrorPage(func(req *http.Request, status int, err error) router.Renderer {
			return pages.Error(status)
		}),
	),
)
```

`fletch.WithRouterOptions(opts ...router.Option)` may be given more than once; options apply in order. With `router.New` directly, pass the same options to it.

`fletch.New` installs a reporter that logs every 5xx *error* a typed handler returns through `slog` at error level, with `method`, `path`, `status`, `request_id`, and `error`. 4xx answers are not logged, and neither is an explicit `PageResult{Status: 503}` returned with a nil error: that is not an error, so the reporter is not invoked. Pass `router.WithErrorReporter(fn)` in `WithRouterOptions` to replace it; `router.ReportedStatus(ctx)` gives the status inside `fn`.

`WithErrorPage` renders HTML errors for `GetPage` and the form routes, and handler errors of `GetHTML`. It gets the original error: do not show it for a 5xx. A nil page, or one that fails to render, falls back to plain text. JSON routes answer `{"error": "..."}` with the same status. 5xx errors go to `WithErrorReporter`.

## HTML forms

`PostForm`, `PutForm`, `PatchForm` and `DeleteForm` take a handler `func(*router.Ctx, *In) (*router.PageResult, error)`. Embed `router.FormErrors` in the input to get every bind error instead of a 400:

```go
type SaveSettings struct {
	router.FormErrors
	Email   string  `form:"email,trim" validate:"required"`
	Notify  bool    `form:"notify"`
	TagIDs  []int64 `form:"tag_ids"`
}

func save(c *router.Ctx, in *SaveSettings) (*router.PageResult, error) {
	if !in.Valid() {
		return router.Page(views.Settings(in)), nil // 422, Cache-Control: no-store
	}
	if err := settings.Save(c.Context(), in); errors.Is(err, settings.ErrEmailTaken) {
		in.AddError("email", "is taken")
		return router.Page(views.Settings(in)), nil
	}
	return router.SeeOther("/settings"), nil // 303
}
```

- A result with a body, no `Location` and no status is answered 422 while the input is not `Valid`. Every 422 page gets `Cache-Control: no-store` unless the result sets one. An explicit `WithStatus` wins.
- `FieldError("email")` returns the first message for a field; `Errors()` returns all of them.
- Booleans read `1`, `t`, `true`, `on`, `yes` as true and `""`, `0`, `f`, `false`, `off`, `no` as false, ignoring case (`router.ParseBool`). An unchecked checkbox sends nothing, so the field stays false.
- A bool takes the last value sent. The Rails pattern of a hidden input before the checkbox, `<input type="hidden" name="notify" value="false">`, therefore reads false when unchecked and true when checked.
- A blank value leaves a number field at zero (use `validate:"required"` to reject it) and is skipped in a number slice, so a hidden `tag_ids=""` sentinel for an empty checkbox group works.
- Slices take every value: `<select multiple>` and checkbox groups bind to `[]string` or `[]int64`.
- `router.BindRequest(r, &dst)` and `router.BindRequestAs[T](r)` bind the same tags in a plain `http.Handler`.

Generated `Bind` methods (`fletch gen`) follow the same rules.

## Shared page state

A `router.RenderKey[T]` carries request-scoped values that every layout needs, such as the current user, the active nav item and the flash message. Set it once in middleware and read it from any view or handler:

```go
var Shell = router.NewRenderKey[ShellProps]("shell")

r.Use(auth.SessionMiddleware(sessions))
r.Use(router.Provide(Shell, func(w http.ResponseWriter, req *http.Request) ShellProps {
	user, _ := auth.User(req.Context())
	msgs, _ := flashes.Pop(w, req)
	return ShellProps{User: user, Nav: req.URL.Path, Flash: msgs}
}))

// in a layout or handler
props := Shell.Get(ctx)
```

`Provide` runs the function at most once per request, on the first `Get`, so JSON routes and redirects never pop the flash. Add it after the middleware whose context values it reads. `Shell.WithValue(ctx, v)` sets a value directly, for tests or a handler that overrides it.

## Rate limiting

`router/ratelimit.New(limit, window, opts...)` is fixed-window middleware. Stores:

- `ratelimit.NewMemoryStore()`: one process (the default).
- `ratelimit.NewCacheStore(c)`: any `cache.Cache` (`cache.Memory()`, `cache/redis`, `cache/postgres`). Exact within one `CacheStore` instance while entries remain cached; across nodes two requests in the same instant can both pass, so the limit is approximate. It is also best-effort on a cache that evicts: if the cache drops a counter before its window ends, the counter resets. Use `ratelimit/postgres`, or `ratelimit/redis` on a deployment that does not evict rate-limit keys, when the limit must hold strictly under eviction or across replicas.
- `ratelimit/postgres` and `ratelimit/redis`: atomic across nodes (Redis requires a non-evicting policy for strict retention).

```go
r.Use(ratelimit.New(10, time.Minute,
	ratelimit.WithStore(ratelimit.NewCacheStore(app.Cache(), ratelimit.WithCachePrefix("login:"))),
	ratelimit.WithMethods(http.MethodPost),
))
```

## Auth checks

`fletch check --json` reports:

- W0201: a struct with binding tags or a `Bind` method has no `Authorize` and does not embed `fletch.Public`. Both count when promoted from an embedded struct of the app module, in the same package or another; a struct that another struct embeds is a mixin and is not reported. Types from other modules are not followed.
- W0207 (warning): `Authorize` only returns nil. Embed `fletch.Public` to say so on purpose.

## Sessions and users

- `auth.SessionMiddleware(authenticator)` puts the caller's subject in the context; `auth.User(ctx)` reads it.
- `auth.RequireUser` answers 401 without one.
- Sessions default to an in-memory store, or `auth.DBSessions(db)` when the app has a database.
- `auth.NewPasswordHasher()` hashes passwords with Argon2id.
- `auth.UserSessionStore` is an optional extension of `auth.SessionStore` (`ListByUser`, `DeleteByUser`). `MemorySessions`, `DBSessions`, and `auth/redis` implement it; check with a type assertion. `SessionCookie.RevokeUser` uses it to sign a user out of every device.
- Sessions record `CreatedAt`, `LastSeenAt` (written at most once a minute), `IP` (`auth.ClientIP(r)`: the host of `r.RemoteAddr`, so run `router.TrustedProxies` first behind a proxy), and `UserAgent` (first 512 bytes). `DBSessions` adds the columns to an existing `fletch_sessions` table on first use.
- `auth.SessionManager` is an optional extension of `UserSessionStore` (`TouchActivity`, `RevokeOthers`); `MemorySessions` and `DBSessions` implement it. A "your devices" page uses `SessionCookie.ListSessions(ctx, userID)`, which returns `[]auth.SessionInfo` with the context's session marked `Current`, `SessionCookie.RevokeSession(ctx, userID, handle)`, and `SessionCookie.RevokeOthers(ctx, userID, keepSessionID)`. `SessionInfo.Handle` names a session without exposing its id, and only a session of `userID` can be revoked by it. With a plain `UserSessionStore` such as `auth/redis`, these still work but `LastSeenAt` is not updated.
- `fletch.WithClock(now)` gives the same clock to the default session store, the session cookie (`SessionCookie`), and the default Quiver queue. A store or queue you build yourself needs the same clock (`auth.WithClock`, `auth.WithCookieClock`, `quiver.WithClock`).

## Login throttling

`auth.NewLoginThrottle(opts...)` limits failed logins per normalized email (trimmed, lowercased) and client IP, so an attacker cannot lock a user out from every network. `auth.WithIPLimit(n)` also caps failures from one IP across all emails, which catches credential stuffing; it is off by default because offices and carriers share IPs.

```go
throttle, _ := auth.NewLoginThrottle(auth.WithMaxAttempts(5), auth.WithWindow(15*time.Minute), auth.WithIPLimit(50))

ip := auth.ClientIP(r)
if wait, err := throttle.Allow(ctx, in.Email, ip); errors.Is(err, auth.ErrTooManyAttempts) {
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	http.Error(w, "too many login attempts", http.StatusTooManyRequests)
	return
}
if !ok { // unknown user or wrong password: count both the same way
	_ = throttle.RecordFailure(ctx, in.Email, ip)
	http.Error(w, "invalid email or password", http.StatusUnauthorized)
	return
}
_ = throttle.Reset(ctx, in.Email, ip) // clears the email+IP count, not the per-IP count
```

After `WithMaxAttempts` failures (default 5) within `WithWindow` (default 15 minutes) the key is refused for `WithLockout` (default: the window) from the last failure. Counters live in a bounded in-process store (`auth.NewMemoryThrottleStore(100000)`); pass `auth.WithThrottleStore(s)` with a `ThrottleStore` over Redis or Postgres to share them across replicas. `auth.WithThrottleClock` sets the clock for tests.

## Impersonation

`auth.NewImpersonation(cookie, authorize, record)` lets support staff act as a user. `authorize(ctx, actor, target)` returns an error to refuse; `record(ctx, auth.ImpersonationEvent)` writes every start, stop, and denial (`admin.ImpersonationAudit(rec)` adapts an `audit.Recorder`). Both are required.

- `im.Start(w, r, target, reason)` refuses a request without a session (`ErrUnauthenticated`), one that is already impersonating (`ErrAlreadyImpersonating`), the actor's own user (`ErrSelfImpersonation`), and whatever `authorize` refuses; each refusal is recorded as `impersonation.denied`. A start whose record fails is undone.
- Starting issues a new session id for the impersonation (`Subject` the target, `ImpersonatorID` the actor) and moves the actor's session to another new id, kept server-side. `im.Stop(w, r)` restores it under a third id. The impersonation keeps the actor's `AuthTime` and `AMR`, never outlives the actor's session, and ends on its next request when the actor's session is revoked (`RevokeUser`, `RevokeOthers`). Logging out of an impersonation ends both sessions.
- `auth.SessionMiddleware` sets `auth.Impersonator(ctx)` and `auth.IsImpersonating(ctx)`; `auth.User(ctx)` is the impersonated user. `auth.WithImpersonator(ctx, id)` sets it for other authenticators.
- `SessionCookie.ListSessions` marks an impersonation session `Impersonated` and leaves out its IP and user agent.

## Sealed tokens

`auth/seal` makes AES-256-GCM tokens for invite, unsubscribe, and reset links. Unlike `auth/signedurl`, the payload is encrypted, not just signed.

```go
s, _ := seal.New(key) // 32 bytes; seal.WithPreviousKeys(old) for rotation
tok, _ := s.Seal("invite", Invite{Org: 7}, 72*time.Hour)
err := s.Open("invite", tok, &inv) // seal.ErrInvalidToken, seal.ErrExpired
```

The purpose is authenticated, so a token sealed for `"invite"` fails to open as `"unsubscribe"` with `ErrInvalidToken`. `SealBytes` and `OpenBytes` skip the JSON step. `seal.WithClock` sets a test clock.
