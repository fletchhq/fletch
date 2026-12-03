// Package goqite is the former name of quiver/sqlite.
//
// Deprecated: use github.com/fletchhq/fletch/quiver/sqlite. This package
// delegates to it and will be removed in a later major version.
package goqite

import (
	"database/sql"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/sqlite"
)

// Table names of the default queue.
//
// Deprecated: use sqlite.DefaultJobsTable and sqlite.DefaultSchedulesTable.
const (
	DefaultJobsTable      = sqlite.DefaultJobsTable
	DefaultSchedulesTable = sqlite.DefaultSchedulesTable
)

// Driver is sqlite.Driver.
//
// Deprecated: use sqlite.Driver.
type Driver = sqlite.Driver

// New returns a queue stored in db.
//
// Deprecated: use sqlite.New.
func New(db *sql.DB, opts ...quiver.Option) quiver.Queue { return sqlite.New(db, opts...) }

// NewWithTables is New with custom table names.
//
// Deprecated: use sqlite.NewWithTables.
func NewWithTables(db *sql.DB, jobs, schedules string, opts ...quiver.Option) quiver.Queue {
	return sqlite.NewWithTables(db, jobs, schedules, opts...)
}

// NewDriver returns a driver on db with the default tables.
//
// Deprecated: use sqlite.NewDriver.
func NewDriver(db *sql.DB) *Driver { return sqlite.NewDriver(db) }

// NewDriverWithTables is NewDriver with custom table names.
//
// Deprecated: use sqlite.NewDriverWithTables.
func NewDriverWithTables(db *sql.DB, jobs, schedules string) *Driver {
	return sqlite.NewDriverWithTables(db, jobs, schedules)
}
