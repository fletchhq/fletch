package blob

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestMigrationSQLDialects(t *testing.T) {
	pg, err := MigrationSQL(DialectPostgres)
	if err != nil {
		t.Fatal(err)
	}
	lite, err := MigrationSQL(DialectSQLite)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"CREATE TABLE IF NOT EXISTS fletch_storage_blobs", "CREATE TABLE IF NOT EXISTS fletch_storage_attachments", `"key" TEXT NOT NULL UNIQUE`, "REFERENCES fletch_storage_blobs (id) ON DELETE RESTRICT", "CHECK (status IN ('pending', 'ready', 'purging'))", "fletch_storage_attachments_record"} {
		if !strings.Contains(pg, want) || !strings.Contains(lite, want) {
			t.Errorf("migration lacks %q", want)
		}
	}
	if !strings.Contains(pg, "created_at TIMESTAMPTZ NOT NULL") || !strings.Contains(pg, "byte_size BIGINT NOT NULL") || !strings.Contains(pg, "expires_at TIMESTAMPTZ,") {
		t.Errorf("postgres types:\n%s", pg)
	}
	if !strings.Contains(lite, "created_at INTEGER NOT NULL") || !strings.Contains(lite, "expires_at INTEGER,") || strings.Contains(lite, "TIMESTAMPTZ") {
		t.Errorf("sqlite types:\n%s", lite)
	}
	if _, err := MigrationSQL("mysql"); err == nil {
		t.Error("unknown dialect accepted")
	}
	if len(Schema()) != 2 || Schema()[0].Name != "fletch_storage_blobs" {
		t.Errorf("schema = %+v", Schema())
	}
}

func TestRebind(t *testing.T) {
	if got := rebind(DialectPostgres, "a = ? AND b IN (?, ?)"); got != "a = $1 AND b IN ($2, $3)" {
		t.Fatalf("postgres = %q", got)
	}
	if got := rebind(DialectSQLite, "a = ?"); got != "a = ?" {
		t.Fatalf("sqlite = %q", got)
	}
}

// recordDriver is a database/sql driver that records each statement and
// its arguments, to check the SQL sent for Postgres without a server.
type recordDriver struct{ log *[]string }

type recordConn struct{ log *[]string }

type recordStmt struct {
	q   string
	log *[]string
}

type recordResult struct{}

func (d recordDriver) Open(string) (driver.Conn, error) { return recordConn(d), nil }
func (c recordConn) Prepare(q string) (driver.Stmt, error) {
	return recordStmt{q: q, log: c.log}, nil
}
func (recordConn) Close() error              { return nil }
func (recordConn) Begin() (driver.Tx, error) { return recordTx{}, nil }

type recordTx struct{}

func (recordTx) Commit() error   { return nil }
func (recordTx) Rollback() error { return nil }

func (s recordStmt) Close() error  { return nil }
func (s recordStmt) NumInput() int { return -1 }
func (s recordStmt) Exec(args []driver.Value) (driver.Result, error) {
	*s.log = append(*s.log, s.q)
	for _, a := range args {
		if _, ok := a.(time.Time); ok {
			*s.log = append(*s.log, "arg:time")
		}
	}
	return recordResult{}, nil
}
func (s recordStmt) Query([]driver.Value) (driver.Rows, error) {
	*s.log = append(*s.log, s.q)
	return nil, errors.New("no rows")
}
func (recordResult) LastInsertId() (int64, error) { return 0, nil }
func (recordResult) RowsAffected() (int64, error) { return 1, nil }

func TestPostgresStatements(t *testing.T) {
	var log []string
	sql.Register("blobrecord", recordDriver{log: &log})
	db, err := sql.Open("blobrecord", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r, err := NewSQLRepository(db, DialectPostgres)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now()
	if err := r.CreateBlob(ctx, Blob{ID: "b1", Key: "k", Disk: "d", Status: StatusReady, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := r.Attach(ctx, Attachment{ID: "a1", Name: "n", RecordType: "users", RecordID: "1", BlobID: "b1", CreatedAt: now}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.MarkReady(ctx, "b1", "k2", 1, "c", "t"); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(log, "\n")
	for _, want := range []string{
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)",
		"CAST($6 AS TIMESTAMPTZ) WHERE EXISTS (SELECT 1 FROM fletch_storage_blobs WHERE id = $7 AND status = 'ready' FOR SHARE) AND NOT EXISTS (SELECT 1 FROM fletch_storage_attachments WHERE record_type = $8 AND record_id = $9 AND name = $10)",
		`SET status = 'ready', "key" = $1, byte_size = $2, checksum = $3, content_type = $4 WHERE id = $5 AND status = 'pending'`,
		"arg:time",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("postgres SQL lacks %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "?") {
		t.Errorf("postgres SQL kept a ? placeholder:\n%s", all)
	}
	if _, err := NewSQLRepository(db, "oracle"); err == nil {
		t.Error("unknown dialect accepted")
	}
	if _, err := NewSQLRepository(nil, DialectSQLite); err == nil {
		t.Error("nil db accepted")
	}
}
