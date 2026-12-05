# Authentication

Fletch ships its authentication stack as standalone Go modules with zero external runtime dependencies and `CGO_ENABLED=0` defaults. Core sessions, password hashing, throttling, and impersonation live in `github.com/fletchhq/fletch/auth`. Social OAuth (`auth/oauth`), TOTP (`auth/totp`), WebAuthn passkeys (`auth/passkey`), JWTs (`auth/jwt`), OIDC (`auth/oidc`), signed URLs (`auth/signedurl`), and token sealing (`auth/seal`) are separate packages you pull in only when you need them.

If you want a working setup without wiring every piece by hand, start with [`fletch make auth`](#starter-auth-scaffold-fletch-make-auth).

## Sessions and Devices

Cookie sessions are handled by `auth.SessionCookie` backed by a session store:

- `auth.MemorySessions` for local development and tests.
- `auth.DBSessions` for SQLite or Postgres in staging and production.

Session metadata (`IP`, `UserAgent`, and `LastSeenAt`) is recorded automatically as requests arrive. Stores that support activity tracking and selective revocation implement the optional `auth.SessionManager` capability interface (`TouchActivity`, `RevokeOthers`), which extends `auth.UserSessionStore`.

`*auth.SessionCookie` exposes three methods for building a "manage active sessions" or "log out other devices" screen:

```go
// List active sessions for a user.
sessions, err := sessionCookie.ListSessions(ctx, userID)

// Keep the caller's current session and revoke every other one.
err = sessionCookie.RevokeOthers(ctx, userID, keepSessionID)

// Revoke one specific session by its opaque handle.
err = sessionCookie.RevokeSession(ctx, userID, handle)
```

`RevokeSession` takes an opaque `handle` rather than raw session token bytes, so you can render session handles safely in HTML forms without exposing active session credentials.

## Passwords and Login Throttling

Password hashing in `auth` uses Argon2id via `auth.NewPasswordHasher(opts...)`, which returns a `*auth.PasswordHasher` with `.Hash(password) (string, error)` and `.Verify(password, encoded) (bool, error)`.

To slow down brute-force login attempts without creating an account-lockout DoS vector, wrap your login handler with `auth.LoginThrottle`:

```go
throttle, err := auth.NewLoginThrottle(/* ThrottleOption... */)
if err != nil {
	return err
}
```

By default, `LoginThrottle` tracks failures per normalized email and client IP pair. One attacker hammering a user's email from their own IP cannot lock that user out from another device or network. Add `auth.WithIPLimit` to also cap total failures per IP and catch credential stuffing across many accounts.

Call `Allow` before verifying the password, `RecordFailure` on either a wrong password or an unknown user (to keep timing and lockout behavior uniform), and `Reset` once authentication succeeds:

```go
retryAfter, err := throttle.Allow(ctx, email, clientIP)
if errors.Is(err, auth.ErrTooManyAttempts) {
	// Return 429 Too Many Requests using retryAfter for Retry-After.
	return
}
if err != nil {
	return
}

if !passwordOK {
	_ = throttle.RecordFailure(ctx, email, clientIP)
	return
}

_ = throttle.Reset(ctx, email, clientIP)
```

## Social OAuth and Account Linking

`github.com/fletchhq/fletch/auth/oauth` is a pure-Go, stdlib-only OAuth 2.0 client and multi-provider router.

### Provider Presets

Built-in provider configs cover the standard providers:

| Preset | Notes |
| --- | --- |
| `oauth.Google()` | Google OAuth 2.0 / OIDC |
| `oauth.GitHub()` | GitHub OAuth |
| `oauth.Apple()` | Sign in with Apple (see below) |
| `oauth.Discord()` | Discord OAuth 2.0 |
| `oauth.Microsoft(tenant)` | Defaults to `"common"`; accepts `"organizations"`, `"consumers"`, or a specific tenant ID |
| `oauth.Slack()` | Slack OAuth |
| `oauth.X()` / `oauth.Twitter()` | OAuth 2.0 with PKCE S256 |
| `oauth.LinkedIn()` | LinkedIn OAuth 2.0 |
| `oauth.GitLab(baseURL)` | Defaults to `https://gitlab.com`; pass a custom URL for self-hosted instances |
| `oauth.Facebook()` | Facebook OAuth 2.0 |

### Sign in with Apple

Apple requires a short-lived ES256 client secret JWT signed with your `.p8` PKCS#8 P-256 private key. Build the config with `oauth.AppleConfig` or construct the dynamic secret source directly with `oauth.NewAppleSecretSource`:

```go
appleSecret := oauth.AppleSecret{
	TeamID:        cfg.AppleTeamID,
	ClientID:      cfg.AppleClientID,
	KeyID:         cfg.AppleKeyID,
	PrivateKeyPEM: cfg.ApplePrivateKeyPEM,
}
appleCfg, err := oauth.AppleConfig(appleSecret, "https://app.example.com/auth/apple/callback")
```

Apple caps client secret lifetimes at 180 days (`oauth.AppleMaxSecretTTL`).

Three Apple quirks are handled by the package:

1. **Form-post callback:** Apple uses `response_mode=form_post`, sending a cross-site `POST` to your callback URL instead of a `GET`.
2. **ID token and first-login profile:** Callback handling verifies `id_token` claims and nonce, and `oauth.MergeAppleUser` merges Apple's `user` JSON payload (which Apple sends only on the very first authorization).
3. **Cross-site account linking:** Browsers withhold `SameSite=Lax` session cookies on cross-site `POST` requests, so the user's existing session is invisible inside Apple's callback. When linking an Apple account, `oauth.Registry` automatically stores the verified link payload in a 2-minute HMAC-signed `SameSite=Lax` pending-link cookie and redirects `303 See Other` to `GET <base>/<provider>/link/complete`, where the session cookie is present.

### Refreshing Access Tokens

Call `(*oauth.Client).Refresh` to exchange a refresh token for a new `*oauth.Token`:

```go
tok, err := client.Refresh(ctx, refreshToken)
```

`Refresh` works with both static client secrets and dynamic secret sources such as Apple's rotating ES256 JWT.

### Multi-Provider Router (`oauth.Registry`)

Use `oauth.Registry` to mount multiple providers under a single prefix:

```go
reg, err := oauth.NewRegistry(sessionStore, hmacSecret /*, RegistryOption... */)
if err != nil {
	return err
}
reg.Add(googleClient)
reg.Add(githubClient)
reg.Add(appleClient)

reg.Mount(mux) // or use reg directly as an http.Handler via ServeHTTP
```

`Registry` mounts five routes per registered provider:

| Route | Purpose |
| --- | --- |
| `GET /auth/{provider}` | Start login flow |
| `GET\|POST /auth/{provider}/callback` | Handle provider redirect or Apple `form_post` callback |
| `POST /auth/{provider}/link` | Start linking a provider to the signed-in user (requires an authenticated user plus CSRF/re-auth check) |
| `GET /auth/{provider}/link/complete` | Same-site handoff endpoint used to finalize cross-site `POST` links |
| `POST /auth/{provider}/unlink` | Unlink a provider (requires CSRF protection and an app guard hook so users cannot remove their last login method) |

State tokens are bound to the originating provider and carry separate login-vs-link intent, preventing state replay across providers or flows.

## Multi-Factor Authentication

Both MFA packages are standalone, stdlib-only leaf modules with no external dependencies.

### TOTP (`github.com/fletchhq/fletch/auth/totp`)

`auth/totp` implements RFC 6238 TOTP (`SHA1` default, with `SHA256` and `SHA512` supported; 6 or 8 digits; 30-second period; ±1 step default clock skew).

Enrollment generates a secret, builds an `otpauth://` URI, and renders an inline SVG QR code in pure Go with no client-side JS or CDN:

```go
secret, err := totp.GenerateSecret()
if err != nil {
	return err
}

t, err := totp.New(/* options */)
if err != nil {
	return err
}

uri := t.URI("MyApp", user.Email, secret)
svg, err := totp.QRCodeSVG(uri /*, options */)
```

Verification runs in constant time:

- `t.Verify(secret, code) (int64, error)` verifies against the current time and returns the matched time step.
- `t.VerifyAt(secret, code, at)` verifies against an explicit timestamp.
- `t.VerifyOnce(ctx, store, key, secret, code) (int64, error)` verifies and records the matched time step in a `totp.ReplayStore` (use `totp.NewMemoryReplayStore()` in single-node dev/tests, or implement `ReplayStore` against your database or Redis in production). Any reuse of the same or an earlier step returns `totp.ErrReplayed`.

Single-use recovery codes are built into the same package:

```go
codes, err := totp.GenerateRecoveryCodes(8)
hash, err := totp.HashRecoveryCode(codes[0])

// Normalize user input (spacing/casing) and match against stored hashes.
norm, ok := totp.NormalizeRecoveryCode(submitted)
matchedIdx, err := totp.VerifyRecoveryCode(norm, storedHashes)
```

Remove the hash at `matchedIdx` once accepted so each recovery code can be used only once.

### Passkeys (`github.com/fletchhq/fletch/auth/passkey`)

`auth/passkey` implements WebAuthn Level 2/3 registration and authentication ceremonies in pure Go using a minimal CBOR decoder and COSE verification for `ES256`, `Ed25519`, and `RS256`.

Create a relying party with `passkey.New`:

```go
rp, err := passkey.New("example.com",
	passkey.WithRPName("Example"),
	passkey.WithOrigins(/* allowed origins */),
)
```

Available options:

- `WithRPName` sets the human-readable relying party name.
- `WithOrigins` sets a static allowlist of origins.
- `WithAllowedOrigin(func(origin string) bool)` accepts a predicate for multi-domain or tenant-subdomain apps where origins are resolved dynamically.
- `WithResidentKey` and `WithUserVerification` configure authenticator requirements.
- `WithChallengeStore` swaps the challenge store (defaults to `passkey.MemoryChallengeStore`; provide a shared store for multi-node deployments).
- `WithClock` injects a clock for tests.

Ceremony flow:

1. **Registration:** call `rp.BeginRegistration(ctx, user, exclude)` to generate creation options, send them to `navigator.credentials.create`, and pass the client response to `rp.FinishRegistration(ctx, userID, response)` to obtain a `*passkey.Credential` to persist.
2. **Login:** call `rp.BeginDiscoverableLogin(ctx)` for usernameless sign-in, or `rp.BeginLogin(ctx, userID, creds)` when the user is already identified. Pass the client assertion to `rp.FinishLogin(ctx, response, lookup)` to verify and receive the updated `*passkey.Credential`.

Sign-count clone detection follows the WebAuthn specification: when either the stored counter or the asserted counter is non-zero, `FinishLogin` rejects `newCount <= oldCount`. Synced passkeys that report `0 -> 0` are permitted.

## Audited Impersonation

Support engineers occasionally need to inspect an account as a specific user. `auth.Impersonation` handles session swapping and audit enforcement so impersonation cannot happen silently:

```go
im, err := auth.NewImpersonation(sessionCookie, authorizeFn, recordFn)
```

- `im.Start(w, r, target, reason)` checks `authorizeFn`. If authorization fails, it rejects the request and records the denied attempt via `recordFn`. If authorized, it parks the actor's real session server-side under a fresh ID, writes the start audit event (rolling back the swap if `recordFn` fails), and issues an impersonation session with `Subject` set to `target` and `ImpersonatorID` set to the actor. Self-impersonation and nested impersonation are rejected.
- `im.Stop(w, r)` restores the actor's parked session, rotates the session ID, and records the stop audit event.

Inspect impersonation state from any downstream handler:

```go
if actorID, ok := auth.Impersonator(r.Context()); ok {
	// Request is running under impersonation started by actorID.
}
if auth.IsImpersonating(r.Context()) {
	// Hide destructive billing or credential actions if needed.
}
```

When using the admin panel, pass `admin.WithImpersonation(im)` to render a persistent exit banner on every admin page (including `403` pages if the impersonated user lacks admin access), serve a CSRF-protected `POST <Path>/_impersonation/exit` endpoint, and attach `impersonator_id` automatically to every admin audit record.

## Starter Auth Scaffold (`fletch make auth`)

Run the generator to scaffold a complete, editable authentication module inside your app:

```bash
fletch make auth [--social] [--passkeys] [--force] [--json]
```

This writes a self-contained `modules/auth/` vertical slice along with Crest views and `ui/emails/` email templates. The generated code belongs to your application and is meant to be read and modified directly.

Out of the box, the scaffold wires up:

- User registration and Argon2id login protected by `auth.LoginThrottle`
- Logout
- Email verification built on `auth/signedurl`
- Single-use password reset
- Magic-link login
- Remember-me persistent tokens (selector + hashed validator rotated on each use)
- TOTP 2FA setup, challenge, and recovery codes
- Active session list with per-device revocation and "Log out other devices"

Optional flags add extra flows when you want them:

- `--social` wires `oauth.Registry` login and account linking.
- `--passkeys` wires `auth/passkey` registration and login endpoints.
- `--force` overwrites existing scaffolded files.
- `--json` emits machine-readable output.

## Post-Quantum Readiness

Fletch uses Go 1.27's standard library post-quantum cryptography with zero external dependencies and `CGO_ENABLED=0`.

### What Works Today

- **Transport (TLS 1.3):** Go enables hybrid `X25519MLKEM768` key exchange by default for TLS 1.3 connections. No extra Fletch configuration is required.
- **Symmetric primitives:** Passwords (Argon2id), session encryption (AES-256-GCM), and cookie/CSRF MACs (HMAC-SHA-256) already use 256-bit keys and maintain strong security margins against Grover's algorithm.
- **JWTs and OIDC (`auth/jwt`, `auth/oidc`):** FIPS 204 module-lattice signatures are available via `crypto/mldsa` using `jwt.MLDSA44`, `jwt.MLDSA65`, and `jwt.MLDSA87`. Wrap keys with `jwt.MLDSAKey` and `jwt.MLDSAPublicKey`, publish public keys via `Key.PublicJWK()` and `jwt.MarshalJWKS(...)`, and verify `kty: "AKP"` JWKS entries in both `auth/jwt` and `auth/oidc`.
- **Asymmetric token sealing (`auth/seal`):** When one service needs to seal short-lived tokens with a public key and another service decrypts them with the private key, use FIPS 203 `ML-KEM-768` combined with HKDF-SHA-256 and AES-256-GCM via `crypto/mlkem`. Create sealers with `seal.NewKEMEncryptor` and `seal.NewKEMDecryptor`, rotate decapsulation keys cleanly with `seal.WithPreviousDecapsulationKeys`, and control test clocks with `seal.WithKEMClock`. KEM tokens use version-2 envelopes (`0x02`) with purpose-bound AAD and expiry, keeping them isolated from symmetric v1 `seal.Sealer` tokens.

### Ecosystem Limits

Fletch cannot upgrade third-party identity providers or browser authenticators on its own:

- **External OAuth/OIDC providers:** Google, GitHub, Apple, and other major providers still sign tokens with classical algorithms (ECDSA, RSA, Ed25519) today. `auth/oidc` already parses and verifies `kty: "AKP"` JWKS sets, so your app can accept post-quantum tokens as soon as upstream IdPs roll them out.
- **WebAuthn / Passkeys:** Platform authenticators and the current FIDO/WebAuthn specifications still rely on classical COSE algorithms (`ES256`, `Ed25519`, `RS256`). Post-quantum passkey verification will be added to `auth/passkey` once FIDO/WebAuthn finalize PQ COSE identifiers and platform authenticators ship them.
