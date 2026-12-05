package blob

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Dialect selects SQL placeholders and column types.
type Dialect string

// The SQL dialects SQLRepository supports.
const (
	DialectSQLite   Dialect = "sqlite"
	DialectPostgres Dialect = "postgres"
)

const (
	blobsTable       = "fletch_storage_blobs"
	attachmentsTable = "fletch_storage_attachments"
)

// Column is one column of a table, with its type in each dialect.
type Column struct {
	Name     string
	SQLite   string
	Postgres string
}

// Table is a table the repository needs.
type Table struct {
	Name    string
	Columns []Column
	// Constraints are table constraints, the same in both dialects.
	Constraints []string
	// Indexes are CREATE INDEX statements, the same in both dialects.
	Indexes []string
}

// Schema returns the tables of fletch_storage_blobs and
// fletch_storage_attachments. Times are INTEGER microseconds on SQLite and
// TIMESTAMPTZ on Postgres. expires_at is when a pending direct upload's
// credential lapses, NULL for other blobs.
func Schema() []Table {
	return []Table{
		{
			Name: blobsTable,
			Columns: []Column{
				{"id", "TEXT PRIMARY KEY", "TEXT PRIMARY KEY"},
				{"key", "TEXT NOT NULL UNIQUE", "TEXT NOT NULL UNIQUE"},
				{"disk", "TEXT NOT NULL", "TEXT NOT NULL"},
				{"filename", "TEXT NOT NULL", "TEXT NOT NULL"},
				{"content_type", "TEXT NOT NULL DEFAULT ''", "TEXT NOT NULL DEFAULT ''"},
				{"byte_size", "INTEGER NOT NULL", "BIGINT NOT NULL"},
				{"checksum", "TEXT NOT NULL DEFAULT ''", "TEXT NOT NULL DEFAULT ''"},
				{"metadata", "TEXT NOT NULL DEFAULT '{}'", "TEXT NOT NULL DEFAULT '{}'"},
				{"status", "TEXT NOT NULL", "TEXT NOT NULL"},
				{"created_at", "INTEGER NOT NULL", "TIMESTAMPTZ NOT NULL"},
				{"expires_at", "INTEGER", "TIMESTAMPTZ"},
			},
			Constraints: []string{"CHECK (status IN ('pending', 'ready', 'purging'))"},
			Indexes:     []string{"CREATE INDEX IF NOT EXISTS fletch_storage_blobs_created_at ON fletch_storage_blobs (created_at)"},
		},
		{
			Name: attachmentsTable,
			Columns: []Column{
				{"id", "TEXT PRIMARY KEY", "TEXT PRIMARY KEY"},
				{"name", "TEXT NOT NULL", "TEXT NOT NULL"},
				{"record_type", "TEXT NOT NULL", "TEXT NOT NULL"},
				{"record_id", "TEXT NOT NULL", "TEXT NOT NULL"},
				{"blob_id", "TEXT NOT NULL REFERENCES fletch_storage_blobs (id) ON DELETE RESTRICT", "TEXT NOT NULL REFERENCES fletch_storage_blobs (id) ON DELETE RESTRICT"},
				{"created_at", "INTEGER NOT NULL", "TIMESTAMPTZ NOT NULL"},
			},
			Indexes: []string{
				"CREATE INDEX IF NOT EXISTS fletch_storage_attachments_record ON fletch_storage_attachments (record_type, record_id, name)",
				"CREATE INDEX IF NOT EXISTS fletch_storage_attachments_blob ON fletch_storage_attachments (blob_id)",
			},
		},
	}
}

// MigrationSQL returns the CREATE statements of Schema for dialect,
// separated by semicolons and safe to run twice.
func MigrationSQL(d Dialect) (string, error) {
	if d != DialectSQLite && d != DialectPostgres {
		return "", fmt.Errorf("blob: unknown dialect %q", d)
	}
	var b strings.Builder
	for _, t := range Schema() {
		fmt.Fprintf(&b, "CREATE TABLE IF NOT EXISTS %s (\n", t.Name)
		var lines []string
		for _, c := range t.Columns {
			typ := c.SQLite
			if d == DialectPostgres {
				typ = c.Postgres
			}
			lines = append(lines, "\t"+quoteIdent(c.Name)+" "+typ)
		}
		for _, c := range t.Constraints {
			lines = append(lines, "\t"+c)
		}
		b.WriteString(strings.Join(lines, ",\n"))
		b.WriteString("\n);\n")
		for _, ix := range t.Indexes {
			b.WriteString(ix + ";\n")
		}
	}
	return b.String(), nil
}

func quoteIdent(name string) string {
	if name == "key" {
		return `"key"`
	}
	return name
}

// SQLRepository is a Repository on database/sql for SQLite or Postgres.
// Run MigrationSQL first (or put it in a migration).
type SQLRepository struct {
	db      *sql.DB
	dialect Dialect
}

var _ Repository = (*SQLRepository)(nil)

// NewSQLRepository returns a repository on db. It does no I/O.
func NewSQLRepository(db *sql.DB, d Dialect) (*SQLRepository, error) {
	if db == nil {
		return nil, errors.New("blob: nil *sql.DB")
	}
	if d != DialectSQLite && d != DialectPostgres {
		return nil, fmt.Errorf("blob: unknown dialect %q", d)
	}
	return &SQLRepository{db: db, dialect: d}, nil
}

// Migrate runs MigrationSQL on the repository's database.
func (r *SQLRepository) Migrate(ctx context.Context) error {
	ddl, _ := MigrationSQL(r.dialect)
	for _, stmt := range strings.Split(ddl, ";\n") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := r.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("blob: migrate: %w", err)
		}
	}
	return nil
}

// Rebind turns ? placeholders into the dialect's form ($1, $2, ... on
// Postgres). Queries here never contain a literal "?".
func (r *SQLRepository) Rebind(q string) string { return rebind(r.dialect, q) }

func rebind(d Dialect, q string) string {
	if d != DialectPostgres {
		return q
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteByte(q[i])
	}
	return b.String()
}

func (r *SQLRepository) timeArg(t time.Time) any {
	if r.dialect == DialectSQLite {
		return t.UTC().UnixMicro()
	}
	return t.UTC()
}

// timeCast types a time parameter in a SELECT list, where Postgres cannot
// infer it from a column.
func (r *SQLRepository) timeCast() string {
	if r.dialect == DialectPostgres {
		return "CAST(? AS TIMESTAMPTZ)"
	}
	return "CAST(? AS INTEGER)"
}

// shareLock makes Attach's ready check lock the blob row on Postgres, so
// it waits for a concurrent MarkPurging and then sees its status.
func (r *SQLRepository) shareLock() string {
	if r.dialect == DialectPostgres {
		return " FOR SHARE"
	}
	return ""
}

type timeScan struct{ t *time.Time }

type nullTimeScan struct{ t **time.Time }

func (s nullTimeScan) Scan(v any) error {
	if v == nil {
		*s.t = nil
		return nil
	}
	var t time.Time
	if err := (timeScan{&t}).Scan(v); err != nil {
		return err
	}
	*s.t = &t
	return nil
}

func (s timeScan) Scan(v any) error {
	switch x := v.(type) {
	case int64:
		*s.t = time.UnixMicro(x).UTC()
	case time.Time:
		*s.t = x.UTC()
	default:
		return fmt.Errorf("blob: cannot scan %T as a time", v)
	}
	return nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

const blobCols = `id, "key", disk, filename, content_type, byte_size, checksum, metadata, status, created_at, expires_at`
const attCols = `id, name, record_type, record_id, blob_id, created_at`

// CreateBlob inserts b.
func (r *SQLRepository) CreateBlob(ctx context.Context, b Blob) error {
	meta := []byte("{}")
	if len(b.Metadata) > 0 {
		var err error
		if meta, err = json.Marshal(b.Metadata); err != nil {
			return err
		}
	}
	var expires any
	if b.ExpiresAt != nil {
		expires = r.timeArg(*b.ExpiresAt)
	}
	_, err := r.db.ExecContext(ctx, r.Rebind(`INSERT INTO fletch_storage_blobs (`+blobCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		b.ID, b.Key, b.Disk, b.Filename, b.ContentType, b.ByteSize, b.Checksum, string(meta), string(b.Status), r.timeArg(b.CreatedAt), expires)
	return err
}

func scanBlob(row interface{ Scan(...any) error }) (Blob, error) {
	var b Blob
	var meta, status string
	if err := row.Scan(&b.ID, &b.Key, &b.Disk, &b.Filename, &b.ContentType, &b.ByteSize, &b.Checksum, &meta, &status, timeScan{&b.CreatedAt}, nullTimeScan{&b.ExpiresAt}); err != nil {
		return Blob{}, err
	}
	b.Status = Status(status)
	if meta != "" && meta != "{}" {
		if err := json.Unmarshal([]byte(meta), &b.Metadata); err != nil {
			return Blob{}, fmt.Errorf("blob: metadata of %s: %w", b.ID, err)
		}
	}
	return b, nil
}

// FindBlob returns the blob with id, or ErrNotFound.
func (r *SQLRepository) FindBlob(ctx context.Context, id string) (Blob, error) {
	b, err := scanBlob(r.db.QueryRowContext(ctx, r.Rebind(`SELECT `+blobCols+` FROM fletch_storage_blobs WHERE id = ?`), id))
	if errors.Is(err, sql.ErrNoRows) {
		return Blob{}, ErrNotFound
	}
	return b, err
}

// MarkReady moves a pending blob to ready at key with its size, checksum,
// and Content-Type. It reports false when the blob was not pending.
func (r *SQLRepository) MarkReady(ctx context.Context, id, key string, byteSize int64, checksum, contentType string) (bool, error) {
	res, err := r.db.ExecContext(ctx, r.Rebind(`UPDATE fletch_storage_blobs SET status = 'ready', "key" = ?, byte_size = ?, checksum = ?, content_type = ? WHERE id = ? AND status = 'pending'`),
		key, byteSize, checksum, contentType, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MarkPurging claims the blob for deletion. It runs the attachment check
// again after the update, in a fresh statement, so an Attach racing the
// claim on Postgres puts the blob back to ready instead of losing its
// object.
func (r *SQLRepository) MarkPurging(ctx context.Context, id string) (bool, error) {
	res, err := r.db.ExecContext(ctx, r.Rebind(`UPDATE fletch_storage_blobs SET status = 'purging' WHERE id = ? AND NOT EXISTS (SELECT 1 FROM fletch_storage_attachments a WHERE a.blob_id = fletch_storage_blobs.id)`), id)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	var attached bool
	if err := r.db.QueryRowContext(ctx, r.Rebind(`SELECT EXISTS (SELECT 1 FROM fletch_storage_attachments WHERE blob_id = ?)`), id).Scan(&attached); err != nil {
		return false, err
	}
	if attached {
		_, err := r.db.ExecContext(ctx, r.Rebind(`UPDATE fletch_storage_blobs SET status = 'ready' WHERE id = ? AND status = 'purging'`), id)
		return false, err
	}
	return true, nil
}

// DeleteUnattached deletes the blob row only if nothing is attached to it,
// and reports whether it did.
func (r *SQLRepository) DeleteUnattached(ctx context.Context, id string) (bool, error) {
	res, err := r.db.ExecContext(ctx, r.Rebind(`DELETE FROM fletch_storage_blobs WHERE id = ? AND NOT EXISTS (SELECT 1 FROM fletch_storage_attachments a WHERE a.blob_id = fletch_storage_blobs.id)`), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *SQLRepository) insertAttachment(ctx context.Context, q execer, a Attachment, exclusive bool) error {
	query := `INSERT INTO fletch_storage_attachments (` + attCols + `) SELECT CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT), ` + r.timeCast() + ` WHERE EXISTS (SELECT 1 FROM fletch_storage_blobs WHERE id = ? AND status = 'ready'` + r.shareLock() + `)`
	args := []any{a.ID, a.Name, a.RecordType, a.RecordID, a.BlobID, r.timeArg(a.CreatedAt), a.BlobID}
	if exclusive {
		query += ` AND NOT EXISTS (SELECT 1 FROM fletch_storage_attachments WHERE record_type = ? AND record_id = ? AND name = ?)`
		args = append(args, a.RecordType, a.RecordID, a.Name)
	}
	res, err := q.ExecContext(ctx, r.Rebind(query), args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err
	}
	var status string
	err = q.QueryRowContext(ctx, r.Rebind(`SELECT status FROM fletch_storage_blobs WHERE id = ?`), a.BlobID).Scan(&status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	case status != string(StatusReady):
		return ErrNotReady
	default:
		return ErrAlreadyAttached
	}
}

// Attach inserts a. With exclusive it fails with ErrAlreadyAttached when
// the record has an attachment of the same name.
func (r *SQLRepository) Attach(ctx context.Context, a Attachment, exclusive bool) error {
	return r.insertAttachment(ctx, r.db, a, exclusive)
}

func (r *SQLRepository) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (r *SQLRepository) detach(ctx context.Context, q execer, recordType, recordID, name string) ([]Attachment, error) {
	old, err := r.findAttachments(ctx, q, recordType, recordID, name)
	if err != nil || len(old) == 0 {
		return old, err
	}
	ids := make([]any, len(old))
	marks := make([]string, len(old))
	for i, a := range old {
		ids[i], marks[i] = a.ID, "?"
	}
	_, err = q.ExecContext(ctx, r.Rebind(`DELETE FROM fletch_storage_attachments WHERE id IN (`+strings.Join(marks, ", ")+`)`), ids...)
	return old, err
}

// Replace removes the record's attachments of a.Name and inserts a in one
// transaction, returning what it removed.
func (r *SQLRepository) Replace(ctx context.Context, a Attachment) ([]Attachment, error) {
	var old []Attachment
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if old, err = r.detach(ctx, tx, a.RecordType, a.RecordID, a.Name); err != nil {
			return err
		}
		return r.insertAttachment(ctx, tx, a, false)
	})
	if err != nil {
		return nil, err
	}
	return old, nil
}

// Detach removes the record's attachments of name and returns them.
func (r *SQLRepository) Detach(ctx context.Context, recordType, recordID, name string) ([]Attachment, error) {
	var old []Attachment
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		old, err = r.detach(ctx, tx, recordType, recordID, name)
		return err
	})
	return old, err
}

// FindAttachments lists a record's attachments, oldest first. An empty name
// lists all of them.
func (r *SQLRepository) FindAttachments(ctx context.Context, recordType, recordID, name string) ([]Attachment, error) {
	return r.findAttachments(ctx, r.db, recordType, recordID, name)
}

func (r *SQLRepository) findAttachments(ctx context.Context, q execer, recordType, recordID, name string) ([]Attachment, error) {
	query := `SELECT ` + attCols + ` FROM fletch_storage_attachments WHERE record_type = ? AND record_id = ?`
	args := []any{recordType, recordID}
	if name != "" {
		query += ` AND name = ?`
		args = append(args, name)
	}
	rows, err := q.QueryContext(ctx, r.Rebind(query+` ORDER BY created_at, id`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		var a Attachment
		if err := rows.Scan(&a.ID, &a.Name, &a.RecordType, &a.RecordID, &a.BlobID, timeScan{&a.CreatedAt}); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PurgeCandidates returns up to limit unattached blobs that are purging, or
// that were created before cutoff and whose ExpiresAt is unset or before now.
func (r *SQLRepository) PurgeCandidates(ctx context.Context, cutoff, now time.Time, limit int) ([]Blob, error) {
	rows, err := r.db.QueryContext(ctx, r.Rebind(`SELECT `+blobCols+` FROM fletch_storage_blobs b WHERE NOT EXISTS (SELECT 1 FROM fletch_storage_attachments a WHERE a.blob_id = b.id) AND (b.status = 'purging' OR (b.created_at < ? AND (b.expires_at IS NULL OR b.expires_at < ?))) ORDER BY b.created_at, b.id LIMIT ?`),
		r.timeArg(cutoff), r.timeArg(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Blob
	for rows.Next() {
		b, err := scanBlob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
