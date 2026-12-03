// Package blob records uploaded files and attaches them to application
// records: blobs live in a storage.Manager disk, their rows and
// attachments in a Repository (SQLRepository for SQLite or Postgres).
package blob

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrNotFound is returned for an unknown blob or attachment.
	ErrNotFound = errors.New("blob: not found")
	// ErrNotReady is returned when a pending blob is attached or opened.
	ErrNotReady = errors.New("blob: blob is not ready")
	// ErrAlreadyAttached is returned by AttachOne when the record already
	// has an attachment of that name; use ReplaceOne.
	ErrAlreadyAttached = errors.New("blob: record already has this attachment")
	// ErrUploadMissing is returned by ConfirmDirectUpload when no object was
	// uploaded.
	ErrUploadMissing = errors.New("blob: direct upload not found in storage")
	// ErrUploadMismatch is returned by ConfirmDirectUpload when the object
	// differs from what was declared.
	ErrUploadMismatch = errors.New("blob: direct upload does not match its declaration")
)

// Status is the life cycle state of a blob.
type Status string

const (
	// StatusPending is a direct upload not yet confirmed.
	StatusPending Status = "pending"
	// StatusReady is a blob whose object is stored and verified.
	StatusReady Status = "ready"
	// StatusPurging is an unattached blob whose objects are being deleted;
	// it cannot be attached or opened.
	StatusPurging Status = "purging"
)

// Blob is one stored file.
type Blob struct {
	ID          string            `json:"id"`
	Key         string            `json:"key"`
	Disk        string            `json:"disk"`
	Filename    string            `json:"filename"`
	ContentType string            `json:"content_type"`
	ByteSize    int64             `json:"byte_size"`
	Checksum    string            `json:"checksum,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Status      Status            `json:"status"`
	CreatedAt   time.Time         `json:"created_at"`
	// ExpiresAt is when a pending direct upload's credential lapses.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Attachment links a blob to a record under a name, such as
// ("users", "42", "avatar").
type Attachment struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	RecordType string    `json:"record_type"`
	RecordID   string    `json:"record_id"`
	BlobID     string    `json:"blob_id"`
	CreatedAt  time.Time `json:"created_at"`
}

// Repository stores blobs and attachments. Methods that change two rows
// do so atomically.
type Repository interface {
	CreateBlob(ctx context.Context, b Blob) error
	FindBlob(ctx context.Context, id string) (Blob, error)
	// MarkReady moves a pending blob to ready at key, its verified object,
	// with its size, checksum, and Content-Type. It reports false when the
	// blob was not pending.
	MarkReady(ctx context.Context, id, key string, byteSize int64, checksum, contentType string) (bool, error)
	// MarkPurging moves an unattached blob to purging, so it can no longer
	// be attached, and reports whether the blob is now purging with nothing
	// attached.
	MarkPurging(ctx context.Context, id string) (bool, error)
	// DeleteUnattached deletes the blob row only if nothing is attached to
	// it, and reports whether it did.
	DeleteUnattached(ctx context.Context, id string) (bool, error)
	// Attach inserts a, which must point at a ready blob. With exclusive it
	// fails with ErrAlreadyAttached when the record has an attachment of
	// the same name.
	Attach(ctx context.Context, a Attachment, exclusive bool) error
	// Replace removes the record's attachments of a.Name and inserts a,
	// returning what it removed.
	Replace(ctx context.Context, a Attachment) ([]Attachment, error)
	// Detach removes the record's attachments of name and returns them.
	Detach(ctx context.Context, recordType, recordID, name string) ([]Attachment, error)
	// FindAttachments lists a record's attachments, oldest first. An empty
	// name lists all of them.
	FindAttachments(ctx context.Context, recordType, recordID, name string) ([]Attachment, error)
	// PurgeCandidates lists unattached blobs, oldest first: purging ones,
	// and ones created before cutoff unless their ExpiresAt is not yet
	// before now. A ready blob keeps its ExpiresAt, so it is not purged
	// while its upload credential could still recreate the staging object.
	PurgeCandidates(ctx context.Context, cutoff, now time.Time, limit int) ([]Blob, error)
}
