---
name: images-and-uploads
description: "Use when showing images, adding image presets, or handling uploads."
---

# Images and uploads

Read when a change renders an image, adds a preset, or accepts an upload.

## Rules

- Render images with `<f:img src=... preset=... alt=...>`; `preset` must be a defined preset name.
- Presets are Go values shared by `app.go` and `fletch.plugins.go`; add widths there, not in templates.
- Uploads go to the storage subsystem (`app.Storage()`); reference them with `images.Stored(key)`.

## Image presets

<!-- fletch:report presets -->
Run `fletch inspect ax_inspect --json` (section `images`) to list them.
<!-- fletch:report-end -->

## Tools

- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")

## Docs

- `fletch docs show assets-and-images`

## Done when

- [ ] Every `<f:img>` names a defined preset and has `alt` text.
- [ ] Uploaded files are validated on the server before they are stored.
