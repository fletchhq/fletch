---
name: routes-and-auth
description: "Use when adding a route, a typed input, an authorization rule, sign-in, sessions, two-factor or passkey login, OAuth providers, or tokens."
---

# Routes and auth

Read when a change adds a route or input, or touches who may sign in or call something.

## Routes and inputs

- Every typed input implements `Authorize(context.Context) error` or embeds `fletch.Public` (`router.Public` without the meta-module) to say on purpose that anyone may call it. `fletch check` reports W0201 when one has neither, and W0207 when `Authorize` only returns nil.
- Bind fields with tags: `path`, `query`, `form`, `json`, `validate`. Run `fletch gen` to write the `_bind.go` binder.
- Route names are unique; patterns start with `/` and a `{param}` fills a whole segment (W01xx).
- For hot, non-blocking routes on `fletch.WithFastServer`, register on `r.Inline()` to run directly on `httpengine`'s event loop without goroutine handoff; keep database and blocking routes off `r.Inline()`.
- Mark hot JSON response structs or slices with `//fletch:json` and run `fletch gen` to emit `fletch_json.go` (`router.JSONAppender`). `c.JSON` and typed JSON routes use `AppendJSON` automatically and fall back to `encoding/json` otherwise.
- Typed routes handle Precognition validate-only requests (`Precognition: true`, optional `Precognition-Validate-Only: field1,field2`) automatically: auth, middleware, binding, and validation run, then the request short-circuits before the handler with `204 No Content` (`Precognition: true`, `Precognition-Success: true`, `Vary: Precognition`) or `422 Unprocessable Entity` JSON (`router.PrecognitionErrors`, `Precognition: true`, `Vary: Precognition`).
- Plain `http.Handler` routes opt in with `router.IsPrecognition`, `router.PrecognitionValidateOnly`, `router.BindRequestErrors` (collects all field errors), `router.PrecognitionRespond`, and `router.PrecognitionVary` (for cached routes).
- On `ServeFast`, Precognition headers are recognized whenever the exchange implements `Header(name) []byte` (`httpengine` does, preserving zero-allocation dispatch).

## Sessions

- `auth.SessionMiddleware(authenticator)` puts the subject in the context; `auth.User(ctx)` reads it and `auth.RequireUser` answers 401 without one. Hash passwords with `auth.NewPasswordHasher()`.
- A "your devices" page uses `SessionCookie.ListSessions`, `RevokeSession`, and `RevokeOthers`; `SessionCookie.RevokeUser` signs a user out everywhere. They need a store that implements `auth.UserSessionStore` (`ListByUser`) or `auth.SessionManager` (`RevokeOthers`); `MemorySessions` and `DBSessions` implement both.
- Throttle logins with `auth.NewLoginThrottle(auth.WithMaxAttempts(n), auth.WithWindow(d))`: call `Allow` first, `RecordFailure` for an unknown user and a wrong password alike, `Reset` on success; answer `auth.ErrTooManyAttempts` with 429 and `Retry-After`.
- Impersonation: `auth.NewImpersonation(cookie, authorize, record)` with both callbacks set; `im.Start` and `im.Stop`, and `auth.Impersonator(ctx)` / `auth.IsImpersonating(ctx)` in handlers. Record events through an audit recorder (`admin.ImpersonationAudit(rec)`).

## Sign-in methods

- OAuth (`auth/oauth`): `oauth.New(oauth.Config{Preset: oauth.GitHub(), ...})` with presets `Google`, `GitHub`, `Apple`, `Discord`, `Microsoft`, `Slack`, `X`, `LinkedIn`, `GitLab`, `Facebook`, or `oauth.OIDC(ctx, issuer, nil)`. `Client.Refresh` renews a token. `oauth.NewRegistry(store, secret, ...)` serves several providers; `OnLink` and `OnUnlink` attach and detach identities, and `OnUnlink` must refuse to remove the last sign-in method.
- TOTP (`auth/totp`): `totp.GenerateSecret`, `t.URI(issuer, account, secret)`, `totp.QRCodeSVG(uri)`; verify with `t.VerifyOnce(ctx, replays, key, secret, code)` so a code works once. Store secrets encrypted and recovery codes hashed (`HashRecoveryCode`, `VerifyRecoveryCode`).
- Passkeys (`auth/passkey`): `passkey.New(rpID, passkey.WithOrigins(...))`, then `BeginRegistration`/`FinishRegistration` and `BeginLogin` or `BeginDiscoverableLogin`/`FinishLogin`. Save the updated `SignCount` after each login.

## Tokens

- `auth/jwt` signs HS256, RS256, ES256, EdDSA, and post-quantum ML-DSA-44/65/87 (`jwt.MLDSAKey`, `jwt.MLDSAPublicKey`); JWKS serves and reads ML-DSA keys as `AKP`. A key is bound to one algorithm.
- `auth/seal` makes purpose-bound encrypted link tokens; `seal.NewKEMEncryptor` and `seal.NewKEMDecryptor` do the same with ML-KEM-768 when the issuer must hold only the public key.

## Tools

- `fletch inspect routes --json`, or routes (MCP server "fletch")
- `fletch inspect check --json`, or check (MCP server "fletch")

## Docs

- `fletch docs show routing-and-auth`
- `fletch docs show security`
- `fletch docs show benchmarks`

## Done when

- [ ] `fletch gen` ran and `fletch check --json` reports no W01xx or W02xx.
- [ ] Each new route has a test for an allowed and a refused caller.
- [ ] Failed logins go through a `LoginThrottle`; secrets and recovery codes are never stored in plain text.
