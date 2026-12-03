package nock

import (
	"database/sql/driver"
	"fmt"
	"strings"
	"time"
)

// timeLayouts mirror data.ScanTime: SQLite's text forms, RFC 3339, and Go's
// Time.String, which the modernc driver writes by default.
var timeLayouts = []string{
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04",
	"2006-01-02T15:04",
	"2006-01-02",
}

// ScanTime converts a database value to a time.Time: a time.Time, or text in
// SQLite's layouts, RFC 3339, or Go's Time.String. Text without a zone is
// UTC. SQLite returns expressions such as MIN(created_at) as text, since an
// expression has no declared type.
func ScanTime(src any) (time.Time, error) {
	var s string
	switch v := src.(type) {
	case time.Time:
		return v, nil
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return time.Time{}, fmt.Errorf("nock: cannot scan %T into a time", src)
	}
	s = strings.TrimSpace(s)
	if i := strings.Index(s, " m="); i >= 0 {
		s = s[:i]
	}
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("nock: cannot parse %q as a time", s)
}

// Time is a time.Time that scans with ScanTime. NULL is an error; use
// NullTime.
type Time struct {
	time.Time
}

// Scan implements sql.Scanner.
func (t *Time) Scan(src any) error {
	if src == nil {
		return fmt.Errorf("nock: cannot scan NULL into nock.Time; use nock.NullTime")
	}
	v, err := ScanTime(src)
	if err != nil {
		return err
	}
	t.Time = v
	return nil
}

// Value implements driver.Valuer.
func (t Time) Value() (driver.Value, error) { return t.Time, nil }

// NullTime is a nullable time that scans with ScanTime.
type NullTime struct {
	Time  time.Time
	Valid bool
}

// Scan implements sql.Scanner.
func (n *NullTime) Scan(src any) error {
	if src == nil {
		n.Time, n.Valid = time.Time{}, false
		return nil
	}
	v, err := ScanTime(src)
	if err != nil {
		n.Time, n.Valid = time.Time{}, false
		return err
	}
	n.Time, n.Valid = v, true
	return nil
}

// Value implements driver.Valuer.
func (n NullTime) Value() (driver.Value, error) {
	if !n.Valid {
		return nil, nil
	}
	return n.Time, nil
}

type timeDest struct{ t *time.Time }

func (d timeDest) Scan(src any) error {
	v, err := ScanTime(src)
	if err != nil {
		return err
	}
	*d.t = v
	return nil
}

type timePtrDest struct{ t **time.Time }

func (d timePtrDest) Scan(src any) error {
	if src == nil {
		*d.t = nil
		return nil
	}
	v, err := ScanTime(src)
	if err != nil {
		return err
	}
	*d.t = &v
	return nil
}

// scanDest lets plain time.Time and *time.Time destinations read the text
// SQLite returns for timestamp expressions.
func scanDest(p any) any {
	switch t := p.(type) {
	case *time.Time:
		return timeDest{t}
	case **time.Time:
		return timePtrDest{t}
	}
	return p
}
