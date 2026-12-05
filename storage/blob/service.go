package blob

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/storage"
)

const purgeBatch = 200

// Service uploads blobs to the disks of a storage.Manager and records them
// in a Repository.
type Service struct {
	disks *storage.Manager
	repo  Repository
	now   func() time.Time
}

// Option configures a Service.
type Option func(*Service)

// WithClock replaces time.Now, for tests.
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// NewService returns a Service. It does no I/O.
func NewService(disks *storage.Manager, repo Repository, opts ...Option) (*Service, error) {
	if disks == nil || repo == nil {
		return nil, errors.New("blob: NewService needs a storage.Manager and a Repository")
	}
	s := &Service{disks: disks, repo: repo, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// Repository returns the service's repository.
func (s *Service) Repository() Repository { return s.repo }

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// keyFor spreads blobs over two directory levels, as large flat
// directories are slow on many file systems.
func keyFor(id string) string { return "blobs/" + id[:2] + "/" + id[2:4] + "/" + id }

// stagingKeyFor is where a direct upload's credential writes. Confirmation
// copies verified bytes out of it, so the credential never reaches a
// ready blob's object.
func stagingKeyFor(id string) string { return "staging/" + id[:2] + "/" + id[2:4] + "/" + id }

// promotedKeyFor is a confirmed direct upload's object. The nonce gives
// each confirmation its own key, so a losing concurrent confirmation
// cannot overwrite the winner's verified bytes.
func promotedKeyFor(id, nonce string) string { return keyFor(id) + "/" + nonce }

// SanitizeFilename keeps the last path element of name, without control
// characters, at most 255 bytes. It returns "blob" for an empty result.
func SanitizeFilename(name string) string {
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '"' {
			return -1
		}
		return r
	}, strings.TrimSpace(name))
	for len(name) > 255 {
		_, size := lastRune(name)
		name = name[:len(name)-size]
	}
	if name == "" || name == "." || name == ".." || name == "/" {
		return "blob"
	}
	return name
}

func lastRune(s string) (rune, int) {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i]&0xC0 != 0x80 {
			return rune(s[i]), len(s) - i
		}
	}
	return 0, 1
}

// UploadOptions are optional settings of Upload.
type UploadOptions struct {
	Metadata           map[string]string
	CacheControl       string
	ContentDisposition string
	Visibility         storage.Visibility
}

type hashReader struct {
	r io.Reader
	h hash.Hash
	n int64
}

func (h *hashReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	h.h.Write(p[:n])
	h.n += int64(n)
	return n, err
}

func (s *Service) disk(name string) (string, storage.Store, error) {
	if name == "" {
		name = s.disks.DefaultName()
	}
	st, err := s.disks.Disk(name)
	return name, st, err
}

// Upload stores r on disk (the default disk when empty) and records a
// ready blob with its SHA-256 and size. An empty contentType is detected.
func (s *Service) Upload(ctx context.Context, disk, filename, contentType string, r io.Reader, opts UploadOptions) (Blob, error) {
	disk, st, err := s.disk(disk)
	if err != nil {
		return Blob{}, err
	}
	id, err := newID()
	if err != nil {
		return Blob{}, err
	}
	b := Blob{ID: id, Key: keyFor(id), Disk: disk, Filename: SanitizeFilename(filename), Metadata: cloneMap(opts.Metadata), Status: StatusReady, CreatedAt: s.now().UTC()}
	hr := &hashReader{r: r, h: sha256.New()}
	meta, err := storage.PutWithOptions(ctx, st, b.Key, hr, storage.PutOptions{
		ContentType: contentType, CacheControl: opts.CacheControl, ContentDisposition: opts.ContentDisposition, Visibility: opts.Visibility,
	})
	if err != nil {
		return Blob{}, err
	}
	b.ContentType = meta.ContentType
	if b.ContentType == "" {
		b.ContentType = contentType
	}
	b.ByteSize, b.Checksum = hr.n, hex.EncodeToString(hr.h.Sum(nil))
	if err := s.repo.CreateBlob(ctx, b); err != nil {
		_ = st.Delete(context.WithoutCancel(ctx), b.Key)
		return Blob{}, err
	}
	return b, nil
}

func cloneMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

// FindBlob returns a blob by ID.
func (s *Service) FindBlob(ctx context.Context, id string) (Blob, error) {
	return s.repo.FindBlob(ctx, id)
}

func (s *Service) readyBlob(ctx context.Context, id string) (Blob, storage.Store, error) {
	b, err := s.repo.FindBlob(ctx, id)
	if err != nil {
		return Blob{}, nil, err
	}
	if b.Status != StatusReady {
		return Blob{}, nil, ErrNotReady
	}
	st, err := s.disks.Disk(b.Disk)
	if err != nil {
		return Blob{}, nil, err
	}
	return b, st, nil
}

// OpenBlob streams a ready blob's bytes.
func (s *Service) OpenBlob(ctx context.Context, id string) (io.ReadCloser, Blob, error) {
	b, st, err := s.readyBlob(ctx, id)
	if err != nil {
		return nil, Blob{}, err
	}
	rc, err := st.Open(ctx, b.Key)
	if err != nil {
		return nil, Blob{}, err
	}
	return rc, b, nil
}

// SignedBlobURL returns a time-limited download URL from the blob's disk.
func (s *Service) SignedBlobURL(ctx context.Context, id string, ttl time.Duration) (string, error) {
	b, st, err := s.readyBlob(ctx, id)
	if err != nil {
		return "", err
	}
	return st.SignedURL(ctx, b.Key, ttl)
}

func (s *Service) attachment(recordType, recordID, name, blobID string) (Attachment, error) {
	if recordType == "" || recordID == "" || name == "" || blobID == "" {
		return Attachment{}, errors.New("blob: record type, record ID, name, and blob ID are required")
	}
	id, err := newID()
	if err != nil {
		return Attachment{}, err
	}
	return Attachment{ID: id, Name: name, RecordType: recordType, RecordID: recordID, BlobID: blobID, CreatedAt: s.now().UTC()}, nil
}

// AttachOne attaches a ready blob as the record's only attachment of name.
// It fails with ErrAlreadyAttached when one exists; use ReplaceOne.
func (s *Service) AttachOne(ctx context.Context, recordType, recordID, name, blobID string) (Attachment, error) {
	a, err := s.attachment(recordType, recordID, name, blobID)
	if err != nil {
		return Attachment{}, err
	}
	return a, s.repo.Attach(ctx, a, true)
}

// ReplaceOne detaches the record's attachments of name and attaches
// blobID in one transaction. The old blobs stay stored until
// PurgeUnattached removes them.
func (s *Service) ReplaceOne(ctx context.Context, recordType, recordID, name, blobID string) (Attachment, []Attachment, error) {
	a, err := s.attachment(recordType, recordID, name, blobID)
	if err != nil {
		return Attachment{}, nil, err
	}
	old, err := s.repo.Replace(ctx, a)
	if err != nil {
		return Attachment{}, nil, err
	}
	return a, old, nil
}

// AttachMany adds blobs to the record's attachments of name.
func (s *Service) AttachMany(ctx context.Context, recordType, recordID, name string, blobIDs ...string) ([]Attachment, error) {
	var out []Attachment
	for _, id := range blobIDs {
		a, err := s.attachment(recordType, recordID, name, id)
		if err != nil {
			return out, err
		}
		if err := s.repo.Attach(ctx, a, false); err != nil {
			return out, fmt.Errorf("blob: attach %s: %w", id, err)
		}
		out = append(out, a)
	}
	return out, nil
}

// Detach removes the record's attachments of name and returns them. The
// blobs stay stored until PurgeUnattached removes them.
func (s *Service) Detach(ctx context.Context, recordType, recordID, name string) ([]Attachment, error) {
	return s.repo.Detach(ctx, recordType, recordID, name)
}

// FindAttachments lists a record's attachments of name, or all of them
// when name is empty.
func (s *Service) FindAttachments(ctx context.Context, recordType, recordID, name string) ([]Attachment, error) {
	return s.repo.FindAttachments(ctx, recordType, recordID, name)
}

// PurgeUnattached deletes blobs that are not attached and were created
// more than olderThan ago: forgotten uploads, detached or replaced files,
// and direct uploads never confirmed whose upload URL has expired. Each
// blob is first marked purging, which stops new attachments, then its
// objects are deleted, then its row. When an object cannot be deleted the
// row stays, purging, and the next run tries again.
func (s *Service) PurgeUnattached(ctx context.Context, olderThan time.Duration) (int, error) {
	if olderThan < 0 {
		return 0, errors.New("blob: olderThan must not be negative")
	}
	now := s.now()
	cutoff := now.Add(-olderThan)
	purged := 0
	var errs []error
	seen := map[string]bool{}
	for {
		blobs, err := s.repo.PurgeCandidates(ctx, cutoff, now.Add(-time.Second), purgeBatch)
		if err != nil {
			return purged, err
		}
		progress := false
		for _, b := range blobs {
			if seen[b.ID] {
				continue
			}
			seen[b.ID] = true
			progress = true
			ok, err := s.purge(ctx, b)
			if err != nil {
				errs = append(errs, fmt.Errorf("blob %s: %w", b.ID, err))
				continue
			}
			if ok {
				purged++
			}
		}
		if len(blobs) < purgeBatch || !progress {
			return purged, errors.Join(errs...)
		}
	}
}

func (s *Service) purge(ctx context.Context, b Blob) (bool, error) {
	ok, err := s.repo.MarkPurging(ctx, b.ID)
	if err != nil || !ok {
		return false, err
	}
	st, err := s.disks.Disk(b.Disk)
	if err != nil {
		return false, err
	}
	keys := []string{b.Key}
	if b.Key != stagingKeyFor(b.ID) {
		keys = append(keys, stagingKeyFor(b.ID))
	}
	if err := storage.DeleteMany(ctx, st, keys); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return false, fmt.Errorf("delete object: %w", err)
	}
	if b.Status != StatusReady {
		// A confirmation that stopped before MarkReady may have left a
		// promoted object; stores that cannot list leave it.
		if _, err := storage.DeletePrefix(ctx, st, keyFor(b.ID)+"/"); err != nil && !errors.Is(err, storage.ErrUnsupported) && !errors.Is(err, storage.ErrNotFound) {
			return false, fmt.Errorf("delete object: %w", err)
		}
	}
	return s.repo.DeleteUnattached(ctx, b.ID)
}

// PurgeUnattachedJob is a quiver job that runs PurgeUnattached. Schedule it
// with quiver.Schedule. OlderThan zero means 24 hours.
type PurgeUnattachedJob struct {
	OlderThan time.Duration `json:"older_than"`
}

// Kind implements quiver.JobArgs.
func (PurgeUnattachedJob) Kind() string { return "storage.purge_unattached" }

// RegisterPurgeWorker registers the PurgeUnattachedJob handler on q.
func RegisterPurgeWorker(q quiver.Queue, svc *Service) {
	quiver.Handle(q, func(ctx context.Context, job *quiver.Job[PurgeUnattachedJob]) error {
		d := job.Args.OlderThan
		if d <= 0 {
			d = 24 * time.Hour
		}
		_, err := svc.PurgeUnattached(ctx, d)
		return err
	})
}
