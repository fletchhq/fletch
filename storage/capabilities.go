package storage

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	// ErrInvalidRange is returned by OpenRange when offset is negative or at
	// or past the end of a non-empty object.
	ErrInvalidRange = errors.New("storage: invalid range")
	// ErrUnknownDisk is returned by Manager.Disk for a name with no store.
	ErrUnknownDisk = errors.New("storage: unknown disk")
)

// Visibility is who may read an object through the provider's own URLs.
type Visibility string

// The visibilities an object can have.
const (
	VisibilityPublic  Visibility = "public"
	VisibilityPrivate Visibility = "private"
)

// ObjectMeta is the full metadata of an object. ETag is quoted. SHA256 is
// hex and may be empty when the provider does not know it.
type ObjectMeta struct {
	Key                string            `json:"key"`
	Size               int64             `json:"size"`
	ModTime            time.Time         `json:"mod_time"`
	ContentType        string            `json:"content_type,omitempty"`
	ETag               string            `json:"etag,omitempty"`
	SHA256             string            `json:"sha256,omitempty"`
	CacheControl       string            `json:"cache_control,omitempty"`
	ContentDisposition string            `json:"content_disposition,omitempty"`
	Visibility         Visibility        `json:"visibility,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
}

// PutOptions are written with an object. An empty ContentType is detected
// from the bytes and the key's extension.
type PutOptions struct {
	ContentType        string
	CacheControl       string
	ContentDisposition string
	Visibility         Visibility
	Metadata           map[string]string
}

// ListOptions controls one page of a listing. With Delimiter "/", keys
// below the next "/" after the prefix collapse into Prefixes. Cursor is the
// NextCursor of the previous page. Limit zero or less means 1000.
type ListOptions struct {
	Delimiter string
	Cursor    string
	Limit     int
}

// ListPage is one page of a listing, in key order. An empty NextCursor
// means the listing is complete.
type ListPage struct {
	Objects    []ObjectMeta `json:"objects"`
	Prefixes   []string     `json:"prefixes,omitempty"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

// Lister lists objects by key prefix.
type Lister interface {
	List(ctx context.Context, prefix string, opts ListOptions) (ListPage, error)
}

// Copier copies an object inside the store, with its metadata.
type Copier interface {
	Copy(ctx context.Context, srcKey, dstKey string) error
}

// BatchDeleter removes many objects in few requests. Missing keys are not
// an error.
type BatchDeleter interface {
	DeleteMany(ctx context.Context, keys []string) error
}

// RangeReader reads part of an object. length zero or less reads to the
// end.
type RangeReader interface {
	OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error)
}

// OptionPutter writes an object with metadata, atomically as Put does.
type OptionPutter interface {
	PutWithOptions(ctx context.Context, key string, r io.Reader, opts PutOptions) (ObjectMeta, error)
}

// MetaStatter returns an object's full metadata, or ErrNotFound.
type MetaStatter interface {
	StatMeta(ctx context.Context, key string) (ObjectMeta, error)
}

// Capability names reported by Capabilities.
const (
	CapList         = "list"
	CapCopy         = "copy"
	CapBatchDelete  = "batch_delete"
	CapRange        = "range"
	CapOptions      = "options"
	CapMeta         = "meta"
	CapUploadSigner = "upload_signer"
)

// Capabilities reports the optional interfaces store implements natively.
// A Manager reports those of its default disk.
func Capabilities(store Store) []string {
	if m, ok := store.(*Manager); ok {
		d := m.Default()
		if d == nil {
			return []string{}
		}
		store = d
	}
	out := []string{}
	if _, ok := store.(Lister); ok {
		out = append(out, CapList)
	}
	if _, ok := store.(Copier); ok {
		out = append(out, CapCopy)
	}
	if _, ok := store.(BatchDeleter); ok {
		out = append(out, CapBatchDelete)
	}
	if _, ok := store.(RangeReader); ok {
		out = append(out, CapRange)
	}
	if _, ok := store.(OptionPutter); ok {
		out = append(out, CapOptions)
	}
	if _, ok := store.(MetaStatter); ok {
		out = append(out, CapMeta)
	}
	if _, ok := store.(UploadSigner); ok {
		out = append(out, CapUploadSigner)
	}
	return out
}
