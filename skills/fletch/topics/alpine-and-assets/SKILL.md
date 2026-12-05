---
name: alpine-and-assets
description: "Use when changing CSS, Tailwind classes, JavaScript entry points, Alpine.js components, static files, or the Content-Security-Policy."
---

# Alpine and assets

Read when a change touches `resources/`, client-side JavaScript, Alpine.js, or the CSP.

## Assets

- Sources live under `resources/` (`assets/` in older apps); templates reference them with `asset("css/app.css")`. A missing file is W0401.
- `fletch assets build` fingerprints, minifies, and compresses them into `public/dist/` with a manifest; commit nothing in `public/dist/`.
- Tailwind v4 is pinned and SHA-256 checked; a stylesheet that starts with `@import "tailwindcss";` uses it. Never build class names from strings (`text-{color}-600`): Tailwind cannot see them.
- JavaScript has three pipelines, chosen by `fletch new --js`: `esbuild` (default, pure Go bundling), `importmap` (`assets.ImportMap`: one fingerprinted file per module, no bundling), and `vite` (`assets.Vite` with `assets.ViteManifest(dist)`; needs a package manager, `--pm npm|pnpm|bun`). Only `vite` needs Node.
- `fletch dev` swaps CSS in the browser without a reload; the production build fingerprints and compresses.

## Alpine.js

- Opt in with `fletch.WithAlpine()`, list `alpine.Element()` in `fletch.plugins.go`, and put `<f:alpine />` in the layout `<head>`, outside any Live root.
- The default build is `@alpinejs/csp`: no arrow functions or arbitrary JavaScript in attributes; put logic in `Alpine.data(...)`, registered in a nonce'd script on `alpine:init`. `alpine.Standard()` needs `'unsafe-eval'`; `fletch check` reports W0315 when code never adds it.
- `$fletch` talks to the nearest Live root: `$fletch.push`, `$fletch.call` (a Promise), `$fletch.on`, and `$fletch.signal(name)` to entangle a property with a Live signal.
- Never put a Go value in an Alpine directive (`x-data={...}`, `@click={...}`): that is W0313. Pass data in `data-*` attributes or through `$fletch.signal`.
- Alpine and Live must not own the same DOM: keep Crest expressions out of `<template x-if>`/`x-for` and wrap Alpine-owned regions in `data-f-ignore`.
- Use the built-in `x-data="fletchPrecognition"` component for live per-field form validation under strict `@alpinejs/csp` (zero `eval`/`new Function`); it sends `Precognition: true` and `Precognition-Validate-Only: <field>` to the form's route.
- Configure it with `data-precognition-debounce` (ms, default `300`), `data-precognition-action`, and `data-precognition-method`, and bind UI state with `errors`, `valid`, `touched`, `validating`, `hasError(name)`, and `isValid(name)`.

## Strict CSP

- `router/secure` sets the CSP and a per-request nonce; scripts and styles come from `'self'` or carry the nonce. Never add `'unsafe-inline'`, and never emit inline `style` attributes.

## Tools

- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")
- `fletch inspect check --json`, or check (MCP server "fletch")

## Docs

- `fletch docs show assets-and-images`
- `fletch docs show alpine`
- `fletch docs show alpine-and-live`

## Done when

- [ ] Every `asset("...")` names a file under `resources/` and `fletch check --json` reports no W0401, W0313, or W0315.
- [ ] The page works under the app's CSP with no `'unsafe-inline'` (and no `'unsafe-eval'` with the CSP build).
- [ ] `fletch assets build` succeeds.
