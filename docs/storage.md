# Storage

`github.com/fletchhq/fletch/storage` is Fletch's object storage contract: a keyed blob store, a manager of named disks, and the optional interfaces providers add on top. It needs nothing outside the standard library. Cloud providers, attachments, and image variants are modules of their own, so an app pays only for what it imports.

```go
disks := storage.NewManager("local", storage.Disk("storage/uploads"))
disks.Register("scratch", storage.Memory())
app := fletch.New(fletch.WithStorageManager(disks))

app.StorageManager().MustDisk("scratch").Put(ctx, "a.txt", strings.NewReader("hi"))
app.Storage() // the default disk, as before
```

Keys are relative, slash-separated, and have no empty, `.`, or `..` parts (`storage.ValidateKey`). An invalid key is `ErrInvalidKey`; a missing object is `ErrNotFound`; an operation a provider cannot do is `ErrUnsupported`.

## Manager

`*storage.Manager` holds named disks and a default.

| Method | |
| --- | --- |
| `NewManager(name, store)` | a manager whose default disk is `store`; empty arguments start it empty |
| `Register(name, store)` | add a disk; the first one on an empty manager becomes the default |
| `SetDefault(name)`, `DefaultName()`, `Default()` | pick or read the default |
| `Disk(name)`, `MustDisk(name)`, `Names()` | look disks up; an empty name is the default |
| `DescribeManager()` | every disk's provider, capabilities, and redacted settings |

A Manager is itself a `Store` that delegates every call, and every optional interface, to its default disk, so code written for one store keeps working. `WithStorageManager` makes the default disk the upload store that `app.Storage()` returns unless you also pass `WithStorage`. An app given only `WithStorage` has a one-disk manager named `default`.

## Optional interfaces and helpers

`Store` is `Put`, `Open`, `Stat`, `Delete`, `SignedURL`, and `Describe`. Providers add any of these:

| Interface | Method | Helper that falls back on plain stores |
| --- | --- | --- |
| `Lister` | `List(ctx, prefix, ListOptions)` | `storage.List` (no fallback: `ErrUnsupported`) |
| `Copier` | `Copy(ctx, src, dst)` | `storage.Copy` (streams through `Open` and `PutWithOptions`), `storage.Move` |
| `BatchDeleter` | `DeleteMany(ctx, keys)` | `storage.DeleteMany`, `storage.DeletePrefix` |
| `RangeReader` | `OpenRange(ctx, key, offset, length)` | `storage.OpenRange` (reads and skips) |
| `OptionPutter` | `PutWithOptions(ctx, key, r, PutOptions)` | `storage.PutWithOptions` (plain `Put`; unsupported options are lost) |
| `MetaStatter` | `StatMeta(ctx, key)` | `storage.StatMeta` (`Stat` plus a Content-Type from the extension) |
| `UploadSigner` | `PresignPut`, `PresignPost` | none: a store that cannot sign returns `ErrUnsupported` |

`storage.Capabilities(store)` reports which of them a store implements natively (`list`, `copy`, `batch_delete`, `range`, `options`, `meta`, `upload_signer`); `fletch ax inspect storage` prints them per disk.

```go
page, _ := storage.List(ctx, disk, "avatars/", storage.ListOptions{Delimiter: "/", Limit: 100})
for _, o := range page.Objects { /* o.Key, o.Size, o.ContentType, o.ETag, o.SHA256 */ }
// page.Prefixes are the "folders"; page.NextCursor continues the listing.

meta, _ := storage.PutWithOptions(ctx, disk, "reports/q1.pdf", r, storage.PutOptions{
	ContentType: "application/pdf", CacheControl: "private, max-age=0", Visibility: storage.VisibilityPrivate,
})
storage.Move(ctx, disk, "tmp/x", "final/x")
n, _ := storage.DeletePrefix(ctx, disk, "tmp/") // the prefix must not be empty
```

`ObjectMeta` carries `Size`, `ModTime`, `ContentType`, a quoted `ETag`, a hex `SHA256` when the provider knows it, `CacheControl`, `ContentDisposition`, `Visibility`, and free `Metadata`. An empty content type is detected from the first bytes and the key's extension (`storage.DetectContentType`).

`storage.ServeObject(w, r, store, key)` serves an object over HTTP with `Range` (206, 416), `ETag` with `If-None-Match` (304), `HEAD`, and headers from its metadata. Types that can run script (HTML, SVG, XML) get a sandbox CSP.

## Disk and Memory

`storage.Disk(root)` keeps objects as files under `root` and their metadata in JSON sidecars under `root/.fletch-meta`, one per key, named by the key's SHA-256 (`.fletch-meta/<h[:2]>/<h>.json`), so no two keys share a sidecar. The sidecars are unreachable through keys: any key whose first segment is `.fletch-meta` in any letter case, or with a segment starting `.fletch-tmp-` (the store's temp files), is `ErrInvalidKey`, and so is a key that passes through a symlink inside the root. They are hidden from `List`, checked against the file's size and mtime, and written for older files on first read. `Put` writes the sidecar before it renames the object into place, so a `Put` that returns an error has not replaced the object. `Delete` of a path under an existing file (`file/child`) is a no-op, like any missing key. `storage.Memory()` keeps everything in process. Both implement every optional interface except `UploadSigner`. Neither does I/O in its constructor: the root is created on the first `Put`.

## Signed local disks

`storage.NewSignedDisk(inner, SignedConfig{Secret, BaseURL})` wraps a store, typically `Disk`, with HMAC-SHA256 signed URLs and a handler that serves them:

```go
signed, _ := storage.NewSignedDisk(storage.Disk("storage/uploads"), storage.SignedConfig{
	Secret:  []byte(os.Getenv("STORAGE_SIGNING_KEY")), // at least 16 bytes; use 32 random bytes
	BaseURL: "/_fletch/storage",
})
app.Router().Mount("/_fletch/storage/", signed.Handler())

url, _ := signed.SignedURL(ctx, "reports/q1.pdf", 10*time.Minute) // GET, HEAD
up, _ := signed.PresignPut(ctx, "inbox/a.png", storage.UploadSignOptions{ContentType: "image/png", MaxSize: 5 << 20})
```

The handler answers signed `GET` and `HEAD` (through `ServeObject`), signed `PUT`, and signed browser form `POST` to the base URL. It checks the key, the expiry, the Content-Type, and the size while streaming, so an upload that passes its limit stores nothing. When the signature names a Content-Type, the first bytes of the upload are sniffed too: HTML labeled `image/png` is refused with 415, while `text/plain; charset=utf-8` matches `text/plain` (`storage.ContentTypeMatches` is the check). Fields are length-prefixed before they are signed, so no field can shift into its neighbour, and the base URL's path is one of them, so two signed disks that share a secret but are mounted at different paths cannot replay each other's URLs. `NewSignedDisk` refuses a secret shorter than 16 bytes and a `BaseURL` that is not a clean absolute path (`/...`, not `//...`) or an `http`/`https` URL without credentials, query, or fragment. `Describe` redacts the secret. A `SignedDisk` cannot encrypt with KMS and returns `ErrUnsupported` for `SSEKMSKeyID`.

## S3, R2, MinIO, and Spaces

`github.com/fletchhq/fletch/storage/s3` is stdlib-only: SigV4, the AWS credential chain (environment, container role, instance profile), multipart uploads, SSE-KMS, `List` (ListObjectsV2 with delimiter and continuation tokens), `Copy`, `DeleteMany` (batches of 1000), `OpenRange`, `PutWithOptions`, `StatMeta`, and presigned `PresignPut` and `PresignPost`.

```go
s, _ := s3.R2(accountID, "uploads", s3.Credentials(key, secret))
s, _ = s3.MinIO("http://localhost:9000", "uploads", s3.Credentials("minioadmin", "minioadmin"))
s, _ = s3.Spaces("nyc3", "uploads")
s  = s3.New(s3.Bucket("uploads"), s3.Region("eu-west-1"), s3.WithSSEKMS("alias/app"))
```

`s3.Store.List(ctx, prefix, opts)` returns one page and implements `storage.Lister`; `s3.Store.ListAll(ctx, prefix)` is the convenience that follows every page. Both ask S3 for URL-encoded keys (`encoding-type=url`) and decode them, so keys with `&`, `<`, spaces, or `%` list correctly. `s3.ListAll` replaced the old `List(ctx, prefix)`; `List` now takes `ListOptions` like every other store.

`Copy` (and so `storage.Move`) succeeds only on a complete `<CopyObjectResult>` with an ETag: a 200 response that carries an S3 `<Error>`, is truncated, or is not valid XML is an error, and `Move` keeps the source.

## Attachments: storage/blob

`github.com/fletchhq/fletch/storage/blob` records uploaded files as blobs and attaches them to application records, in the spirit of Active Storage. Bytes live on a disk; rows live in a `Repository`, and `blob.NewSQLRepository(db, blob.DialectSQLite|DialectPostgres)` implements it on `database/sql`.

```go
repo, _ := blob.NewSQLRepository(db, blob.DialectSQLite)
repo.Migrate(ctx) // or run blob.MigrationSQL(dialect) in your own migration
svc, _ := blob.NewService(app.StorageManager(), repo)

b, _ := svc.Upload(ctx, "local", "avatar.png", "image/png", r, blob.UploadOptions{})
svc.AttachOne(ctx, "user", "42", "avatar", b.ID)       // ErrAlreadyAttached if one exists
svc.ReplaceOne(ctx, "user", "42", "avatar", other.ID)
svc.AttachMany(ctx, "post", "7", "photos", ids...)
url, _ := svc.SignedBlobURL(ctx, b.ID, time.Hour)
```

Two tables: `fletch_storage_blobs` (`id`, `key`, `disk`, `filename`, `content_type`, `byte_size`, `checksum`, `metadata`, `status` of `pending`, `ready`, or `purging`, `created_at`, `expires_at`) and `fletch_storage_attachments` (`id`, `name`, `record_type`, `record_id`, `blob_id` referencing blobs with `ON DELETE RESTRICT`, `created_at`). Times are `INTEGER` microseconds on SQLite and `TIMESTAMPTZ` on Postgres. `blob.Schema()` describes both dialects.

**Direct uploads.** `svc.CreateDirectUpload` records a pending blob and signs a `PUT` (or browser `POST`) for exactly the declared size and content type to a staging key (`staging/...`); the blob's `expires_at` is when that signature lapses. The disk must be an `UploadSigner` (a `SignedDisk` or `storage/s3`). The client uploads straight to storage, then `svc.ConfirmDirectUpload(ctx, id)` reads the staged bytes once, checking the size, the declared media type against the sniffed bytes, and the checksum, while writing them to the blob's own key under `blobs/`, and only then turns the blob `ready` and deletes the staged copy. The upload URL can only ever write the staging key, so reusing it after confirmation cannot change a ready blob. The handler rejects trailing input after the JSON body and answers unexpected failures with a bare `internal error`. `svc.DirectUploadHandler(opts)` serves both steps as JSON (`POST <mount>` and `POST <mount>/<id>/confirm`) with `MaxSize`, `AllowedContentTypes`, and an `Authorize` hook; mount it behind authentication.

**Orphans.** `svc.PurgeUnattached(ctx, olderThan)` deletes blobs, and their objects, that nothing is attached to and that were created more than `olderThan` ago; a pending direct upload waits until its `expires_at` has also passed. Each blob turns `purging` first (it can no longer be attached), then its objects are deleted, then its row. If storage refuses a delete the row stays `purging` and the error is returned, so the next run (a Quiver retry) finishes the job without leaking objects. `blob.RegisterPurgeWorker(queue, svc)` registers the Quiver job `storage.purge_unattached` so a schedule can run it.

## Image variants: storage/variants

`github.com/fletchhq/fletch/storage/variants` makes resized copies of stored images in pure Go (JPEG, PNG, GIF, and WebP in; JPEG or PNG out), caches them under content-addressed keys, and serves them through HMAC-signed URLs.

```go
vs, _ := variants.New(variants.Config{
	Sources: app.StorageManager(), Cache: app.StorageManager().MustDisk("cache"),
	Secret: secret, BaseURL: "/_fletch/variants",
})
app.Router().Mount("/_fletch/variants/", vs.Handler())
u, _ := vs.SignedURL("local", "avatars/ada.png", variants.Transform{Mode: variants.ResizeToFill, Width: 128, Height: 128}, time.Hour)
```

Modes are `limit` (shrink inside the box, never enlarge), `fit`, and `fill` (cover and crop the centre). Limits are checked before the image is decoded, so a decompression bomb is refused cheaply: `DefaultMaxInputBytes` 25 MiB, `DefaultMaxInputPixels` 25,000,000, `DefaultMaxOutputDimension` 4096. `AllowedTransforms` pins the sizes the handler serves even with a valid signature.

## Testing: storagetest

```go
fake := storagetest.Fake()
app := fletch.New(fletch.WithStorage(fake))
// ... exercise the code ...
fake.AssertExists(t, "avatars/ada.png")
fake.AssertSize(t, "avatars/ada.png", 1024)
fake.AssertContentType(t, "avatars/ada.png", "image/png")
fake.AssertCount(t, "avatars/", 1)
fake.AssertMissing(t, "tmp/x")
```

A provider author runs `storagetest.Run` (the base contract) and `storagetest.RunExtendedSuite` (list, copy, ranges, options, metadata) against a constructor.

## Configuration

`fletch new` writes `config/storage.yaml` (or a `storage:` block in `config/app.yaml` with `--single-config`):

```yaml
default: local
disks:
  local:
    driver: local            # local (alias disk), memory, s3, r2, minio, spaces
    root: storage/uploads
    url: /_fletch/storage/local
    signing_secret: ${STORAGE_SIGNING_KEY:-dev-local-storage-secret}
```

The scaffolded `bootstrap/storage.go` builds those disks into a `*storage.Manager`, passes it to `fletch.WithStorageManager`, and mounts each signed disk's handler at its `url`. It refuses the public development secret in production. The local disk lives in `storage/uploads`, not `storage/`, because the SQLite database is `storage/app.db` and must not be listable or signable. To add an S3-compatible disk, `go get github.com/fletchhq/fletch/storage/s3` and add a case to `newDisks` that calls `s3.New`, `s3.R2`, `s3.MinIO`, or `s3.Spaces`.

The `fletch` CLI reads the same file, so a disk configured once is available to `fletch storage` and the dev dashboard.

## fletch storage

```
fletch storage ls [prefix] [--disk <name>] [--delimiter /] [--limit 100] [--cursor <c>] [--json]
fletch storage stat <key> [--disk <name>] [--json]
fletch storage put <key> <local-file|-> [--disk <name>] [--content-type <t>] [--cache-control <v>] [--visibility public|private] [--json]
fletch storage get <key> [dest-file|-] [--disk <name>]
fletch storage rm <key...> [--disk <name>] [--prefix] [--json]
fletch storage sign <key> [--disk <name>] [--ttl 15m] [--method GET|PUT] [--content-type <t>] [--max-size <bytes>] [--json]
```

- The disks come from `config/storage.yaml` or `config/app.yaml`. With no config, a `storage/` directory becomes a local disk named `local`.
- `--disk` picks a disk; the default is `storage.default`. An unknown disk lists the configured ones.
- `get` writes to stdout without a destination, so it pipes. `put <key> -` reads stdin.
- `rm --prefix` removes everything whose key starts with the argument and refuses an empty one; end the prefix with `/` to stay inside a folder. Without `--prefix`, missing keys are reported and are not an error.
- `sign` needs a disk that can sign: a local disk with a `signing_secret`, or an s3 disk. A relative `url` is joined with `app.url`.
- `--json` prints one document on stdout; messages go to stderr.

`fletch ax inspect storage` lists the disks with their provider, capabilities, and redacted settings, from the running app when it can be inspected (`"source": "app"`) and from the config files otherwise (`"source": "config"`). Secrets, access keys, and signing keys are never printed.

## Dev dashboard

The Storage panel browses, uploads to, signs, and deletes objects on every disk. See [dev-dashboard.md](dev-dashboard.md).
