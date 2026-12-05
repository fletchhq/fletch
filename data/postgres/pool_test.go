package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/postgres"
)

func TestOpenPoolDoesNoIOAndRedacts(t *testing.T) {
	start := time.Now()
	p, err := postgres.OpenPool(context.Background(), "postgres://app:s3cr3t-pw@192.0.2.1:5432/appdb?sslmode=disable",
		postgres.WithMaxConns(9), postgres.WithMinConns(0), postgres.WithMaxConnLifetime(30*time.Minute),
		postgres.WithAcquireTimeout(2*time.Second), postgres.WithStatementTimeout(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if time.Since(start) > time.Second {
		t.Fatal("OpenPool dialed")
	}
	cfg := p.Pool().Config()
	if cfg.MaxConns != 9 || cfg.MaxConnLifetime != 30*time.Minute || cfg.ConnConfig.RuntimeParams["statement_timeout"] != "5000" {
		t.Fatalf("pool config: max %d lifetime %v params %v", cfg.MaxConns, cfg.MaxConnLifetime, cfg.ConnConfig.RuntimeParams)
	}
	d := p.Describe()
	if d.Provider != "data.postgres" || d.Settings["max_conns"] != "9" || d.Settings["acquire_timeout"] != "2s" || d.Settings["replica"] != "false" || d.Settings["password"] != data.Redacted {
		t.Fatalf("describe = %+v", d)
	}
	for k, v := range d.Settings {
		if strings.Contains(v, "s3cr3t-pw") {
			t.Fatalf("setting %q leaks the password", k)
		}
	}
	if p.Replica() != p.DB || p.ReplicaPool() != nil {
		t.Fatal("with no replica, Replica should be the primary")
	}
	if got := data.DialectOf(p.DB); got != data.Postgres {
		t.Fatalf("DialectOf = %q", got)
	}
	if _, err := postgres.OpenPool(context.Background(), "postgres://app:leak-me@host:notaport/db"); err == nil || strings.Contains(err.Error(), "leak-me") {
		t.Fatalf("bad DSN error = %v", err)
	}
}

func postgresURL(t *testing.T) string {
	t.Helper()
	for _, k := range []string{"FLETCH_TEST_POSTGRES_URL", "FLETCH_TEST_POSTGRES_DSN"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	t.Skip("set FLETCH_TEST_POSTGRES_URL to run against a real Postgres")
	return ""
}

// ownDatabase creates a database for one test and drops it afterwards.
func ownDatabase(t *testing.T) string {
	t.Helper()
	base := postgresURL(t)
	admin, err := postgres.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	rand.Read(b)
	name := "data_it_" + hex.EncodeToString(b)
	if _, err := admin.ExecContext(context.Background(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close()
	})
	u, _ := url.Parse(base)
	u.Path = "/" + name
	return u.String()
}

type recorder struct {
	mu   sync.Mutex
	ops  []string
	errs int
}

func (r *recorder) StartQuery(ctx context.Context, op, query string) (context.Context, func(error)) {
	return ctx, func(err error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.ops = append(r.ops, op+" "+query)
		if err != nil {
			r.errs++
		}
	}
}

func TestMigrateDirAdvisoryLock(t *testing.T) {
	dsn := ownDatabase(t)
	ctx := context.Background()
	fsys := fstest.MapFS{
		"0001_a.sql": {Data: []byte(`CREATE TABLE lock_a (id INT); SELECT pg_sleep(0.2);`)},
		"0002_b.sql": {Data: []byte(`CREATE TABLE lock_b (id INT);`)},
	}
	var wg sync.WaitGroup
	done := make([][]string, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := postgres.OpenPool(ctx, dsn)
			if err != nil {
				errs[i] = err
				return
			}
			defer p.Close()
			done[i], errs[i] = data.MigrateDir(ctx, p.DB, fsys)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, d := range done {
		total += len(d)
	}
	if total != 2 {
		t.Fatalf("applied %v across replicas, want each file once", done)
	}
}

func TestPoolIntegration(t *testing.T) {
	dsn := ownDatabase(t)
	ctx := context.Background()
	rec := &recorder{}
	replicaPool, err := postgres.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer replicaPool.Close()
	p, err := postgres.OpenPool(ctx, dsn, postgres.WithObserver(rec), postgres.WithReplica(replicaPool.Pool()), postgres.WithStatementTimeout(150*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err := p.ExecContext(ctx, `CREATE TABLE obs_t (id INT)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := p.Replica().QueryRowContext(ctx, `SELECT COUNT(*) FROM obs_t`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("replica read: %d, %v", n, err)
	}
	if _, err := p.Pool().Exec(ctx, `INSERT INTO obs_t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ExecContext(ctx, `SELECT pg_sleep(1)`); err == nil {
		t.Fatal("statement_timeout did not cancel a slow statement")
	}
	rec.mu.Lock()
	ops := strings.Join(rec.ops, "\n")
	errCount := rec.errs
	rec.mu.Unlock()
	for _, want := range []string{"exec CREATE TABLE obs_t", "exec INSERT INTO obs_t", "query SELECT pg_sleep(1)"} {
		if !strings.Contains(ops, want) {
			t.Errorf("observer missed %q:\n%s", want, ops)
		}
	}
	if errCount != 1 {
		t.Errorf("observer saw %d errors, want 1", errCount)
	}
	err = data.ReadOnlyTx(ctx, p.DB, data.Postgres, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO obs_t VALUES (2)`)
		return err
	})
	if err == nil {
		t.Fatal("write in a read-only transaction succeeded")
	}
}
