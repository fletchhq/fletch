# Alpine.js

Fletch serves Alpine.js 3.17.6 and a `$fletch` plugin that connects Alpine components to the nearest Live root. It is opt-in: an app without `fletch.WithAlpine` mounts no Alpine routes and links none of the scripts into its binary.

## Turn it on

```go
// bootstrap/app.go
fletch.New(
	fletch.WithAlpine(), // or fletch.WithAlpine(alpine.Standard())
	...
)
```

```go
// fletch.plugins.go
alpine "github.com/fletchhq/fletch/elements/alpine"
...
alpine.Element(),
```

```crest
<!-- ui/layouts/app.crest -->
<head>
  <f:alpine />
</head>
```

`<f:alpine />` renders two deferred script tags, the `$fletch` plugin first and then Alpine, with the request's CSP nonce from `router/secure`. Put it in the layout, outside any Live root. Without `WithAlpine` it fails to render with `alpinert.ErrNotEnabled`.

`WithAlpine` also writes `data-f-signals` (signal name to id) on every Live root, so `$fletch.signal` can find signals by name. `fletch ax inspect` reports an `alpine` subsystem with the version, mode, and paths.

## Builds and CSP

| Build | How | CSP | Expressions |
| --- | --- | --- | --- |
| `@alpinejs/csp` (default) | `fletch.WithAlpine()` | Works under `script-src 'self' 'nonce-…'` | Property access, calls, object literals, assignments; no arrow functions or arbitrary JS. Put logic in `Alpine.data(...)` |
| `alpinejs` | `fletch.WithAlpine(alpine.Standard())` | Needs `'unsafe-eval'` in `script-src` | Any JavaScript, such as `x-data="{ open: false }"` with `@click="open = !open"` |

With `alpine.Standard()` both builds are served and `<f:alpine />` uses the standard one; `<f:alpine mode="csp" />` still picks the CSP build. Without it, `<f:alpine mode="standard" />` fails with `alpine.ErrStandardDisabled`.

`fletch check` warns with W0315 when the app uses the standard build and none of its Go code mentions `'unsafe-eval'`. Adding `'unsafe-eval'` to `script-src` in your `secure.Config` is the signal that the choice was deliberate.

Register components in a nonce'd inline script, or a same-origin file, that runs before the deferred Alpine script:

```html
<script nonce="{nonce}">
document.addEventListener("alpine:init", () => {
  Alpine.data("menu", function () {
    return { open: this.$fletch.signal("Open"), toggle() { this.open = !this.open } };
  });
});
</script>
```

## `$fletch`

`$fletch` talks to the closest `[data-f-live]` ancestor of the element. It works before the Live runtime has connected: up to 32 pushes and calls wait for the connection and go out in order once it opens. A call still waiting for its answer when the connection drops rejects with `W6014` (`connection lost`), since the answer would have come on that connection; the server may or may not have run it. A 33rd event before the connection opens rejects with `W6014` at once.

| Call | Does |
| --- | --- |
| `$fletch.push(name, payload)` | Sends `name` and `payload` to the view's `HandleEvent(c, name, payload)`, as a hook's `pushEvent` does. |
| `$fletch.call(name, payload)` | `push` that returns a Promise. It resolves after the server's diff for this event is applied, and rejects with an `Error` that carries `code`, `msg`, and `field` when `HandleEvent` fails (for example `W6005`). |
| `$fletch.on(name, fn)` | Calls `fn(payload)` for each `c.PushEvent(name, payload)` of the view. The listener is removed when Alpine tears the element down. Returns nothing, so `x-init="$fletch.on(...)"` is safe. |
| `$fletch.signal(name)` | Entangles an Alpine property with a Live signal: `x-data="{ open: $fletch.signal('Open') }"`. Names are Go field names, case-insensitive, as `$open` in Crest. |
| `$fletch.root` | The Live root element, or null. |

`call` and `push` go through `HandleEvent`, never to an action method by name: Live binds only the action refs the last render produced, and a by-name call would reach actions the page never rendered.

`$fletch.signal` keeps three things in step: the Alpine property, the Live signal store (so Crest's `show=`, `text=`, `class:`, and `bind:` update), and values the server sets with `Set`. Alpine writes stay on the client, like `bind:`: the server sees them only through the normal signal rules, and re-asserts a `Shared` signal on the next event. Use `Local` signals for Alpine-owned UI state, and send values the server needs with `$fletch.call`.

## Live patches and component lifecycle

When the page has Alpine, the Live runtime keeps components in step with patches:

- Before it removes an element (a block that goes away, a replaced branch, a removed keyed row, a full re-render), it calls `Alpine.destroyTree`, so `destroy()` runs and `$fletch.on` listeners go away.
- After it inserts elements, it calls `Alpine.initTree` before it fires the frame's `PushEvent`s, so a component added by a diff receives the events sent with that diff.
- Keyed rows that only move keep their Alpine state.
- A `data-f-ignore` element with an `id` that Live keeps across a re-render keeps its Alpine state too.

The runtime does this only when `window.Alpine` exists; it has no dependency on Alpine.

Alpine and Live must not both own the same DOM. Keep Crest dynamic expressions out of `<template x-if>` and `<template x-for>`, whose content Alpine clones, and out of anything an Alpine directive rewrites (`x-html`, `x-text`). Wrap such regions in `data-f-ignore` when Live should leave them alone.

## Crest attributes

Alpine attributes pass through Crest unchanged. Quoted values are static text, never `{expressions}`:

```crest
<div x-data="{ open: false, items: [{ id: 1 }] }" :class="{ 'is-open': open }"
     @click.outside="open = false" x-on:keydown.escape.window="open = false" x-cloak>
  <ul x-show="open" x-transition:enter="transition ease-out duration-100">...</ul>
</div>
```

They render as escaped HTML attributes (`'` becomes `&#39;`, `&&` becomes `&amp;&amp;`), which the browser decodes before Alpine reads them. They can sit beside `class`, `class:`, and `on:` on the same element.

A Go value in an Alpine directive (`x-data={...}`, `@click={...}`, `:class={...}`, any `x-*` except `x-transition*` and `x-ref`) is W0313: Alpine evaluates the value as JavaScript, so it would be script injection. Pass data in a `data-*` attribute and read it in `Alpine.data`, or use `$fletch.signal`.

## Without the fletch meta-module

`github.com/fletchhq/fletch/alpine` is a standalone, stdlib-only module:

```go
b := alpine.New()                    // alpine.New(alpine.Standard())
for _, p := range b.Paths() {        // /_fletch/alpine/<name>.<hash>.js
	mux.Handle(p, b.Handler())
}
tags, err := b.Tags("", nonce)      // or alpine.ModeCSP, alpine.ModeStandard
```

For `<f:alpine />` outside Fletch, install `alpinert.WithTags(ctx, fn)` in each request's context. For `$fletch.signal`, give the Live handler `live.WithSignalNames(func(*http.Request) bool { return true })`.

Alpine.js is © 2019-2025 Caleb Porzio and contributors, MIT licensed. The embedded `cdn.min.js` builds are unmodified; the license is in `alpine/dist/LICENSE.md`.

## Live validation with fletchPrecognition

Fletch registers a built-in `x-data="fletchPrecognition"` component that runs under strict `@alpinejs/csp` with no `eval` or `new Function`. It validates fields against the form's own route as the user types by sending `Precognition: true` and `Precognition-Validate-Only: <field>`.

```html
<form method="post" action="/signup" x-data="fletchPrecognition">
  <input name="email" :aria-invalid="hasError('email')">
  <p x-show="hasError('email')" x-text="errors.email"></p>
</form>
```

### Configuration attributes

- `data-precognition-debounce`: debounce delay in milliseconds (default `300`).
- `data-precognition-action`: override the target URL instead of the form's `action`.
- `data-precognition-method`: override the HTTP method instead of the form's `method`.

### Component state and methods

- `errors`: map of field names to validation error messages.
- `valid`: map of field names to boolean validation results.
- `touched`: tracks fields the user has interacted with.
- `validating`: indicates an in-flight validation request.
- `hasError(name)`: returns whether the named field currently has an error.
- `isValid(name)`: returns whether the named field has been validated with no errors.
