// Package data holds Fletch's thin database helpers: carrying a *sql.DB in a
// context, read-only transactions, and directory migrations. It depends on
// nothing outside the standard library and has no ORM; drivers live in
// data/sqlite and data/postgres, and code generation is left to Bob.
package data

import (
	"context"
	"database/sql"
	"net/url"
	"regexp"
	"strings"
)

// Redacted replaces secret setting values in a Description.
const Redacted = "[redacted]"

// Description is what a database handle reports about itself for
// `fletch ax inspect`. Settings are already redacted.
type Description struct {
	Provider string            `json:"provider"`
	Settings map[string]string `json:"settings,omitempty"`
}

// Describer is implemented by the handles that data/sqlite and data/postgres
// return.
type Describer interface {
	Describe() Description
}

type dbKey struct{}

// WithDB returns a context that carries db.
func WithDB(ctx context.Context, db *sql.DB) context.Context {
	return context.WithValue(ctx, dbKey{}, db)
}

// DB returns the database stored by WithDB, or nil.
func DB(ctx context.Context) *sql.DB {
	db, _ := ctx.Value(dbKey{}).(*sql.DB)
	return db
}

var (
	secretKV = regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|sslpassword|apikey|api_key)\s*=\s*('(?:[^'\\]|\\.)*'|\S+)`)
	secretQS = regexp.MustCompile(`(?i)([?&][A-Za-z_]*(?:password|passwd|pwd|secret|token|apikey|api_key)[A-Za-z_]*)=[^&\s]*`)
	secretQ  = regexp.MustCompile(`(?i)(password|passwd|pwd|secret|token|sslpassword|apikey|api_key|authtoken)`)
)

// RedactDSN hides credentials in a connection string: the password of a URL's
// userinfo, secret-looking URL query parameters, and secret-looking key=value
// pairs. The result is safe to log and to show in Describe.
func RedactDSN(dsn string) string {
	if strings.Contains(dsn, "://") {
		if u, err := url.Parse(dsn); err == nil {
			if u.User != nil {
				if _, has := u.User.Password(); has {
					u.User = url.UserPassword(u.User.Username(), Redacted)
				}
			}
			if q := u.Query(); len(q) > 0 {
				for k := range q {
					if secretQ.MatchString(k) {
						q.Set(k, Redacted)
					}
				}
				u.RawQuery = q.Encode()
			}
			return u.String()
		}
		return Redacted
	}
	dsn = secretQS.ReplaceAllString(dsn, "${1}="+Redacted)
	return secretKV.ReplaceAllString(dsn, "$1="+Redacted)
}
