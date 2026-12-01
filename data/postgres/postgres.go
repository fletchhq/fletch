// Package postgres opens PostgreSQL databases with the pure-Go pgx stdlib
// driver and describes them with the credentials redacted.
package postgres

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/data"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// DB is a *sql.DB that can describe itself for `fletch ax inspect`.
type DB struct {
	*sql.DB
	desc data.Description
}

// Describe reports the provider and connection facts with no credentials.
func (d *DB) Describe() data.Description {
	set := make(map[string]string, len(d.desc.Settings))
	for k, v := range d.desc.Settings {
		set[k] = v
	}
	return data.Description{Provider: d.desc.Provider, Settings: set}
}

// Open returns a database for a URL or key=value DSN. It parses the DSN but
// does not connect; the first query dials. Errors never contain the DSN's
// credentials.
func Open(dsn string) (*DB, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		msg := strings.ReplaceAll(err.Error(), dsn, data.Redacted)
		return nil, fmt.Errorf("postgres: invalid DSN %s: %s", data.RedactDSN(dsn), data.RedactDSN(msg))
	}
	set := map[string]string{
		"dsn":      data.RedactDSN(dsn),
		"host":     cfg.Host,
		"port":     strconv.Itoa(int(cfg.Port)),
		"database": cfg.Database,
		"user":     cfg.User,
		"tls":      strconv.FormatBool(cfg.TLSConfig != nil),
	}
	if cfg.Password != "" {
		set["password"] = data.Redacted
	}
	return &DB{DB: stdlib.OpenDB(*cfg), desc: data.Description{Provider: "data.postgres", Settings: set}}, nil
}
