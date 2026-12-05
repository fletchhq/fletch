---
name: storage
description: "Use when storing files or uploads, adding a storage disk, or serving stored objects."
---

# Storage

Read when a change stores, reads, or serves files.

## Rules

- Named disks are configured in `config/storage.yaml` (or a `storage:` block in `config/app.yaml`); reach them with `app.StorageManager().Disk(name)`, the default with `app.Storage()`.
- Keys are relative and slash-separated; match `storage.ErrNotFound` and `storage.ErrInvalidKey` with `errors.Is`.
- Direct-to-bucket uploads use a `storage.UploadSigner` (such as `storage/s3`); never let the browser pick the key.
- `fletch storage ls|stat|put|get|rm|sign [--disk <name>]` manages objects from the CLI; `fletch ax inspect storage` lists the disks with their providers and redacted settings.

## Tools

- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")

## Docs

- `fletch docs show storage`

## Done when

- [ ] Keys are built on the server and errors are matched with `errors.Is`.
- [ ] Tests use `tk.Storage` instead of a real disk or bucket.
