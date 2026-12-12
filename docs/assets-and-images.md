# Assets and images

## Assets

Source assets live under `assets/`: `app.css`, `js/`, `img/`, `icons/`, `static/`, and plugin artifacts in `gen/`. Templates reference them with `asset("app.css")`; the resolver returns the fingerprinted URL from the manifest when there is one.

- CSS goes through Tailwind v4. Fletch pins the standalone CLI (4.3.5) and its SHA-256 for each OS and architecture, downloads it once into the user cache, and refuses to run a binary whose hash does not match.
- `assets/app.css` starts with `@import "tailwindcss";`. Tailwind scans `.crest` files for classes. Never build a class name from parts (`text-{color}-600`): Tailwind cannot see it.
- JavaScript and TypeScript entry points under `js/` go through esbuild.
- Everything else is copied.
- The production build (`Build` in `assets/pipeline`) fingerprints, rewrites `url()` references, adds SRI hashes and `.br`/`.gz` siblings, and writes `manifest.json`.
- `fletch check --json` reports W0401 when `asset("...")` names a file that is not under `assets/`.

## Public files

```go
app := fletch.New(
	fletch.WithPublicFile("/favicon.ico", icons, "site.ico"),
	fletch.WithPublicFS("/downloads", downloads),
	fletch.WithAssetsHandler(assetHandler),
)
```

`WithPublicFile(path string, files fs.FS, name string)` maps an exact GET and HEAD path to one file. `WithPublicFS(prefix string, files fs.FS)` serves regular files relative to a non-root prefix: `/downloads/guide.pdf` reads `guide.pdf`. There are no directory listings or dotfiles. Supply a curated, concurrency-safe filesystem such as `embed.FS`. Symlinks can escape `os.DirFS`.

`WithAssetsHandler(h http.Handler)` replaces the `/assets/` handler without changing the resolver or stripping the path. Check hosts in that handler. An exact public alias below `/assets/` takes precedence and bypasses that check. Both public options apply across hosts. Use `rt.Host(...).Handle` for tenant-specific files.

`fletch.New` panics on overlapping public paths, conflicting non-root mounts or reserved paths. Keep `/_fletch`, `/healthz`, `/readyz`, `/metrics`, their descendants and any configured metrics route clear. Don't mount a second `/assets/` tree. Admin registration rejects overlaps in either direction with a panel path or a hosted root panel's non-root mount prefixes.

## In dev

`fletch dev` serves `/assets/*` from the dev pipeline. A CSS change, or a `.crest` change that may add classes, rebuilds the stylesheets and pushes a `css` event: the browser swaps the stylesheet without a reload. Other asset changes push a `reload`.

## Images

`images.New(...)` is the image service: a pure-Go processor, a variant store, sources (`static` for repo images, `storage` for uploads, optional remote allowlist), and presets.

```go
var Hero = images.Preset{Name: "hero", Widths: []int{640, 960, 1280}, Fit: images.Cover}
app := fletch.New(fletch.WithImages(images.New(images.WithPresets(Hero))))
```

Render with `<f:img src="img/hero.jpg" preset="hero" alt="...">`: srcset, intrinsic size, `<picture>` sources, and an optional placeholder. Put presets in a package both `app.go` and `fletch.plugins.go` import, so templates and the compiler agree.

## Uploads

Store uploads with the storage subsystem (`app.Storage()`, disk under `data/uploads` by default) and render them with `images.Stored(key)`. Arbitrary transforms need `images.WithSignedTransforms(key)`.

`fletch ax inspect images --json` lists formats, sources, and presets.
