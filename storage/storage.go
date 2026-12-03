// Package storage is Fletch's object storage contract: a small keyed blob
// store with a disk and an in-memory implementation. It depends on nothing
// outside the standard library; cloud providers live in their own modules.
package storage

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"
)

var (
	// ErrNotFound is returned when a key has no object.
	ErrNotFound = errors.New("storage: not found")
	// ErrUnsupported is returned for operations a provider cannot do, such as
	// SignedURL on the disk store.
	ErrUnsupported = errors.New("storage: unsupported")
	// ErrInvalidKey is returned for keys that are empty, absolute, or escape
	// the store with "..".
	ErrInvalidKey = errors.New("storage: invalid key")
)

// Redacted replaces secret setting values in a Description.
const Redacted = "[redacted]"

// ObjectInfo describes a stored object.
type ObjectInfo struct {
	Key     string    `json:"key"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

// Description is what a Store reports about itself for `fletch ax inspect`.
// Settings are already redacted.
type Description struct {
	Provider string            `json:"provider"`
	Settings map[string]string `json:"settings,omitempty"`
}

// Store is a keyed blob store. Keys are slash-separated relative paths.
// Implementations must not do I/O in their constructors.
type Store interface {
	// Put writes the object atomically: readers see the old or the new bytes.
	Put(ctx context.Context, key string, r io.Reader) error
	// Open returns the object's bytes, or ErrNotFound.
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	// Stat returns the object's metadata, or ErrNotFound.
	Stat(ctx context.Context, key string) (ObjectInfo, error)
	// Delete removes the object. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
	// SignedURL returns a time-limited direct URL, or ErrUnsupported.
	SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error)
	// Describe reports the provider for AX inspection.
	Describe() Description
}

// ValidateKey checks a key and returns it in clean slash form.
func ValidateKey(key string) (string, error) {
	if key == "" || strings.ContainsAny(key, "\x00\\") || strings.HasPrefix(key, "/") {
		return "", ErrInvalidKey
	}
	parts := strings.Split(key, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", ErrInvalidKey
		}
	}
	if len(parts[0]) == 2 && parts[0][1] == ':' {
		return "", ErrInvalidKey
	}
	return key, nil
}

// UploadSignOptions constrains a direct-to-store browser upload.
type UploadSignOptions struct {
	// Expires is how long the signature is valid. Zero means 15 minutes.
	Expires time.Duration
	// ContentType, when set, is the only Content-Type the upload may use.
	ContentType string
	// MinSize and MaxSize bound the uploaded object's size in bytes. MaxSize
	// zero means no upper bound.
	MinSize, MaxSize int64
	// SSEKMSKeyID, when set, requires server-side encryption with this
	// KMS key.
	SSEKMSKeyID string
}

// PresignedUpload is a time-limited URL for a single HTTP PUT. The client
// must send Headers unchanged.
type PresignedUpload struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers,omitempty"`
	Expires time.Time         `json:"expires"`
}

// PresignedPost is a browser form upload: POST multipart/form-data to URL
// with Fields first and the file last, in a field named "file".
type PresignedPost struct {
	URL     string            `json:"url"`
	Fields  map[string]string `json:"fields"`
	Expires time.Time         `json:"expires"`
}

// UploadSigner is implemented by stores that can authorize a client to
// upload directly, such as S3. A store that cannot returns ErrUnsupported.
type UploadSigner interface {
	PresignPut(ctx context.Context, key string, opts UploadSignOptions) (PresignedUpload, error)
	PresignPost(ctx context.Context, key string, opts UploadSignOptions) (PresignedPost, error)
}
