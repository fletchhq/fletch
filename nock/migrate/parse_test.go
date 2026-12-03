package migrate_test

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
)

func TestParse(t *testing.T) {
	m, err := migrate.Parse("20261202100000_create_listings.sql", []byte("-- a note\n-- +fletch no-transaction\n-- +fletch up\nCREATE TABLE t (id INT);\n\n-- +fletch down\nDROP TABLE t;\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "20261202100000" || m.Name != "create_listings" || !m.NoTransaction ||
		m.Up != "CREATE TABLE t (id INT);" || m.Down != "DROP TABLE t;" || len(m.Checksum) != 64 {
		t.Fatalf("parsed = %+v", m)
	}
	plain, err := migrate.Parse("0001_init.sql", []byte("CREATE TABLE a (id INT);\n"))
	if err != nil || plain.Up != "CREATE TABLE a (id INT);" || plain.Down != "" || plain.NoTransaction {
		t.Fatalf("plain = %+v, %v", plain, err)
	}
	if _, err := migrate.Parse("init.sql", nil); err == nil {
		t.Fatal("a name without a version was accepted")
	}
	if _, err := migrate.Parse("1_x.sql", []byte("-- +fletch sideways\n")); err == nil {
		t.Fatal("an unknown directive was accepted")
	}
}

func TestLoadOrdersAndRejectsDuplicates(t *testing.T) {
	ms, err := migrate.Load(fstest.MapFS{
		"20261202100000_b.sql": {Data: []byte("-- +fletch up\nB;")},
		"9_a.sql":              {Data: []byte("A;")},
		"snapshot.json":        {Data: []byte("{}")},
		"sub/1_x.sql":          {Data: []byte("X;")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].Version != "9" || ms[1].Version != "20261202100000" {
		t.Fatalf("order = %+v", ms)
	}
	_, err = migrate.Load(fstest.MapFS{"1_a.sql": {Data: []byte("A;")}, "1_b.sql": {Data: []byte("B;")}})
	if err == nil || !strings.Contains(err.Error(), "share version 1") {
		t.Fatalf("duplicate versions: %v", err)
	}
}

func TestFreshRefusesProductionWithoutForce(t *testing.T) {
	m := migrate.New(nock.Wrap(nil, nock.SQLite), fstest.MapFS{})
	if _, err := m.Fresh(t.Context(), migrate.FreshOptions{IsProduction: true}); !errors.Is(err, migrate.ErrProduction) {
		t.Fatalf("err = %v", err)
	}
}
