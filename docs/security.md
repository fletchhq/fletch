# Security

This is the v1.0 security review of four surfaces: Live handler refs, session ids and cookies, the runtime AX endpoints, and the image endpoint. Each section lists what holds, what was fixed, and the test that guards it. The last section is the RFC 6455 conformance run.

## Live handler refs

A client event names a handler ref (`h0`, `2.h0`, `3.k42.h1`). The session looks the ref up in the handler table of its own last render and nothing else.

- **Forged refs** (unknown names, method names, refs of rows that never existed) get err `W6004` and run nothing.
- **Stale refs**: every render replaces the table, so the ref of a row the last render removed gets `W6004`.
- **Cross-session isolation**: dispatch is strictly session-local — a socket or SSE stream is attached to one session and looks up refs only in that session's own table. Ref strings are positional (`h0`, `1.k1.h0`) and can repeat across sessions, but a session can never invoke another session's handler; a ref bound only in session A returns `W6004` on session B.
- **Fixed: the table was unbounded.** A render that binds one handler per row of a huge list kept them all. `live.WithMaxHandlers(n)` now caps handler refs per render (default 10,000; `n <= 0` removes the cap). A dead render over the cap answers 500. A live session that grows past it is evicted with err `W6012` and close 1011.
- **Client frames are bounded**: a WebSocket message is at most 32 KiB, an SSE join body 256 KiB, and an event `POST` 32 KiB. Events beyond the mailbox (default 256) close the connection with `W6002` and are never dropped silently.

Tests: `live/handlerref_test.go`, `TestHandlerTableIsCapped` in `live/security_test.go`.

## Session ids and cookies

**Live sid.** A session id is 128 bits from `crypto/rand`. The sid the client holds is `id.HMAC-SHA256(secret, id|binding)`, checked with `hmac.Equal`. A sid lives only as long as its server session: the pending TTL (15 s) before the socket attaches, then the grace period (30 s) after it drops. A sid for a session that is gone remounts a fresh session as the caller, carrying only the client-sent `Recovery`, which is untrusted input.

- **Fixed: the id part was not canonical.** The id is now 22 characters of strict base64url that decode to 16 bytes, so it can never contain the `|` that separates it from the binding. Before this, a sid could be re-split across that boundary and still verify.
- **Binding**: with `live.WithSessionBinding(fn)`, the sid is signed together with the caller's auth session key. A join or event `POST` from another auth session (or none) gets `W6007` and close 1008, and nothing mounts. Binding is opt-in. **Apps with signed-in users should set it**, using the auth cookie value as the key, as `examples/taskflow` does. Without it, a leaked sid can be attached by anyone who holds it while the session lives.
- Without `live.WithSecret`, each process uses a random 32-byte key. Give a key of at least 32 random bytes so sids survive restarts and work across nodes.
- An SSE stream id is 128 bits from `crypto/rand`. With a binding set, an event `POST` must also match the stream's binding.

**Auth cookie.** `auth.SessionCookie` stores a 256-bit `crypto/rand` id signed with HMAC-SHA256, checked with `hmac.Equal`. The secret must be at least 32 bytes. The cookie is `HttpOnly`, `SameSite=Lax`, and `Secure` by default. Expiry is enforced on the server: an expired session is deleted on load, whatever the cookie says. `Logout` deletes the session.

- **Fixed: Login left the earlier session alive.** `Login` now deletes the session named by the request's own cookie before it issues the new one.
- Truncated, extended, bit-flipped, re-signed, and foreign-secret cookies are all refused.

Tests: `TestSidIDMustBeCanonical` in `live/security_test.go`, `TestSessionBinding` and `TestSSESessionBinding` in `live`, `auth/security_test.go`.

## Runtime AX endpoints

`POST /_fletch/ax/{live_state,query,jobs}` exist only in binaries built with `-tags fletchdev`, which `fletch dev` builds. A release build has no route and no session tracking (`TestDevAXIsOffWithoutTheTag`). `query` runs in a read-only transaction with a 200-row cap and a 1 MiB body limit. The `fletch dev` proxy answers any path that cleans to `/_fletch/ax/` with 404, so a page can only reach the tools through the dev socket.

- **Fixed: only the peer address was checked.** That let two callers through. A DNS-rebinding page arrives from a loopback peer with `Host: attacker.example`. A reverse proxy or tunnel on the same machine (ngrok, cloudflared, nginx) relays the public internet from a loopback peer. A tool call is now refused with 403 unless all of these hold:
  - the peer is a loopback address,
  - `Host` is `localhost` or a loopback IP,
  - there is no `Origin` and no `Sec-Fetch-Site` header, so no browser request gets through,
  - there is no `Forwarded`, `X-Forwarded-For`, `X-Forwarded-Host`, or `X-Real-IP` header.

  `fletch dev` calls the app directly and sends none of these headers.
- The dev socket is a Unix socket in `os.TempDir()`, at a path derived from the app path, with permissions from the umask. On macOS the temp dir is per user. On Linux `/tmp` is shared, so another local user can see the path. Mode `0600`, or a per-user directory, would close that. This is a follow-up in `cmd/fletch/runner`.

Test: `TestDevAXRefusesRebindingBrowsersAndProxies` in `devax_test.go`.

## Image endpoint

`/_fletch/img/` serves two URL forms. Preset URLs serve only the preset's own widths and formats. Signed URLs need `images.WithSignedTransforms`.

- **Paths.** Keys are unescaped once, then checked with `fs.ValidPath`, which refuses `..`, absolute paths, and empty or `.` keys. Encoded forms (`%2e%2e`, `%2F`, `%5C`, double encoding) end as 404. `storage` disk keys go through `os.Root`.
  - **Fixed: symlinks escaped `assets/`.** The default static source was `os.DirFS("assets")`, which follows symlinks. It now opens each file through `os.Root`, so a symlink or `..` cannot lead out of `assets/`.
  - **Fixed: hosted keys allowed backslashes.** Keys with `\` are now refused for hosted origin URLs, since some origins treat `\` as a path separator.
- **SSRF.** Remote refs need an https allowlist (`WithRemote`). URLs with credentials are refused. Every redirect hop (at most 3) is checked against the list. The address is checked when the connection is dialed, so a DNS answer that changes after the URL check cannot reach an internal host. Refused addresses: loopback, private, link-local and metadata (`169.254.169.254`), CGNAT, ULA, documentation, multicast, reserved, and IPv6 forms that embed one of them (mapped, NAT64, 6to4). There is no proxy from the environment. A fetch is bounded to 10 s and 50 MiB, with 64 KiB of headers.
- **Decode bombs.** An original is read through a 50 MiB cap. Its header is probed with `image.DecodeConfig` before any pixel decode, and over 40 megapixels is refused. The output size is checked again before resampling.
  - **Fixed: generation and original reads were not bounded.** Each generation holds an original and its decoded pixels in memory, and a cold header check reads the whole original. `images.WithConcurrency(n)` caps how many of these run at once (default `GOMAXPROCS`); requests over the cap wait, and give up when the request is cancelled.
- **Signatures.** A signature is HMAC-SHA256 over `kind:key?<canonical op>`. It is checked with `hmac.Equal` before the op is validated or anything is read. There is one algorithm and no algorithm field in the URL, so there is nothing to confuse.
  - **Fixed: fit and format were free text.** A forged `fmt` could hold `?` and `&q=`, which moved the boundary between key and op in the signed string. Those signatures could not produce an image, but they verified. `fit` must now be `cover`, `contain`, `within`, or empty, and the format must match `[a-z0-9]{0,16}`, both when signing and when serving.
  - Signed URLs do not expire. That is by design: a variant is content-addressed and cacheable for a year. The signature stops clients from minting new sizes; it is not an access grant. Stored refs pass the `Authorizer` on every request and are `private, no-store`.
- **Response headers.** Every response sets `X-Content-Type-Options: nosniff`. Image responses also send `Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; sandbox`, so even a processor that emits SVG cannot run script. An empty type falls back to `application/octet-stream`. The pure-Go processor encodes only JPEG and PNG.

Tests: `images/security_test.go`, plus the existing `remote_test.go` and `conformance_test.go`.

## RFC 6455 conformance (Autobahn)

`TestAutobahn` in `live/autobahn_test.go` runs the `crossbario/autobahn-testsuite` fuzzing client in Docker. It targets an echo server that uses Live's own `acceptSocket` and `readMessage`. The config is `live/testdata/autobahn/fuzzingclient.json`. The echo raises the read limit to 64 MiB for the 9.x large-message cases; Live itself keeps 32 KiB. Run it with:

```sh
FLETCH_AUTOBAHN=1 go test -run TestAutobahn -timeout 30m ./live
```

On Linux it uses host networking; elsewhere the container reaches the host as `host.docker.internal`.

**Fixed: text messages were not checked for UTF-8.** `coder/websocket` leaves this check to the application. Live now fails the connection with close 1007 on a text message that is not valid UTF-8 (RFC 6455 section 8.1). Before the fix, the run had 76 FAILED cases: 75 in section 6, plus 7.5.1.

Result on 2026-12-02 (`coder/websocket` v1.8.15, all 517 cases):

| Result | Cases |
| --- | --- |
| OK | 293 |
| NON-STRICT | 4 |
| INFORMATIONAL | 3 |
| UNIMPLEMENTED | 216 |
| FAILED | 1 |

- **NON-STRICT** (6.4.1 to 6.4.4): invalid UTF-8 inside a fragmented message is caught when the message ends, not at the first bad fragment. The suite accepts this.
- **INFORMATIONAL** (7.1.6, 7.13.1, 7.13.2): close behaviour the suite records without judging.
- **UNIMPLEMENTED** (12.x, 13.x): permessage-deflate, which Live turns off.
- **FAILED** (7.5.1): a close frame whose reason is invalid UTF-8 is answered with the peer's own code instead of 1002 or 1007. `coder/websocket` writes that reply inside `Read`, before Live sees the frame, and excludes this case from its own Autobahn run. The connection closes either way. The test lists 7.5.1 as a known upstream failure, and any other FAILED case fails the test.

## Fuzzing

Four Go fuzz targets cover the parsers that read untrusted bytes:

| Target | Package | Input |
| --- | --- | --- |
| `FuzzParse` | `crest/tools/compiler` | `.crest` source, parsed with and without raw tags, then compiled |
| `FuzzDecodeFrame` | `live` | Live client frames |
| `FuzzProbeImage` | `images` | image originals, probed and then processed |
| `FuzzVerifySignedURL` | `images` | signed image URLs |

Run one with, for example:

```sh
go test -run '^$' -fuzz '^FuzzParse$' -fuzztime 10s ./tools/compiler
```

The first runs found two bugs. Each crasher is now a seed and a regression test.

- **Fixed: a stray `/` in a tag hung the parser.** In `<x</div>` the lexer read an empty attribute name at the `/` without moving forward, so `ast.Parse` looped forever. An empty attribute name is now an error that consumes the byte, and tag names stop at `<`. Test: `TestMalformedTagsTerminate` in `crest/ast`.
- **Fixed: a GIF frame smaller than its screen panicked.** The probe reads a GIF's logical screen size, but decoding returns only the first frame, which can be smaller or offset. Resampling used the probed size and sliced past the frame's pixels. The processor now plans from the decoded bounds and refuses empty or oversized frames. Test: `TestProcessUsesDecodedFrameBounds` in `images`.
