package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
)

// Observer sees the statements a database runs, for traces and metrics. Its
// methods use only standard library types, so an implementation does not
// need to import data. Methods are called from many goroutines at once and
// must not block.
type Observer interface {
	// StartQuery is called before a statement runs. op is "query" or
	// "exec". The driver gets the returned context. end gets the driver's
	// error; for a query it is called when the driver returns the rows, not
	// when they are read. It gets driver.ErrSkip when the driver asked
	// database/sql to prepare the statement instead, and the prepared
	// statement's run is then observed on its own.
	StartQuery(ctx context.Context, op, query string) (context.Context, func(err error))
}

// The ops StartQuery reports.
const (
	OpQuery = "query"
	OpExec  = "exec"
)

// ObserveConnector returns a Connector whose connections report every query
// and exec to o. Open the database with sql.OpenDB.
func ObserveConnector(c driver.Connector, o Observer) driver.Connector {
	return &observedConnector{c: c, o: o}
}

// OpenObserved opens a database like sql.Open, with every query and exec
// reported to o. Like sql.Open it does no I/O.
func OpenObserved(driverName, dsn string, o Observer) (*sql.DB, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	drv := db.Driver()
	db.Close()
	var c driver.Connector = dsnConnector{dsn: dsn, d: drv}
	if dc, ok := drv.(driver.DriverContext); ok {
		if c, err = dc.OpenConnector(dsn); err != nil {
			return nil, err
		}
	}
	return sql.OpenDB(ObserveConnector(c, o)), nil
}

type dsnConnector struct {
	dsn string
	d   driver.Driver
}

func (c dsnConnector) Connect(context.Context) (driver.Conn, error) { return c.d.Open(c.dsn) }
func (c dsnConnector) Driver() driver.Driver                        { return c.d }

type observedConnector struct {
	c driver.Connector
	o Observer
}

func (c *observedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.c.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &observedConn{Conn: conn, o: c.o}, nil
}

func (c *observedConnector) Driver() driver.Driver { return c.c.Driver() }

func (c *observedConnector) Close() error {
	if cl, ok := c.c.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}

type observedConn struct {
	driver.Conn
	o Observer
}

var (
	_ driver.ConnPrepareContext = (*observedConn)(nil)
	_ driver.ConnBeginTx        = (*observedConn)(nil)
	_ driver.ExecerContext      = (*observedConn)(nil)
	_ driver.QueryerContext     = (*observedConn)(nil)
	_ driver.Pinger             = (*observedConn)(nil)
	_ driver.SessionResetter    = (*observedConn)(nil)
	_ driver.Validator          = (*observedConn)(nil)
	_ driver.NamedValueChecker  = (*observedConn)(nil)
)

func (c *observedConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *observedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var (
		st  driver.Stmt
		err error
	)
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err = p.PrepareContext(ctx, query)
	} else {
		st, err = c.Conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &observedStmt{Stmt: st, conn: c.Conn, o: c.o, query: query}, nil
}

// BeginTx refuses the options database/sql refuses for a driver without
// ConnBeginTx.
func (c *observedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	if opts.Isolation != driver.IsolationLevel(sql.LevelDefault) {
		return nil, errors.New("sql: driver does not support non-default isolation level")
	}
	if opts.ReadOnly {
		return nil, errors.New("sql: driver does not support read-only transactions")
	}
	return c.Conn.Begin()
}

func (c *observedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	ex, isCtx := c.Conn.(driver.ExecerContext)
	legacy, isLegacy := c.Conn.(driver.Execer)
	if !isCtx && !isLegacy {
		return nil, driver.ErrSkip
	}
	ctx, end := c.o.StartQuery(ctx, OpExec, query)
	var (
		res driver.Result
		err error
	)
	if isCtx {
		res, err = ex.ExecContext(ctx, query, args)
	} else {
		var vals []driver.Value
		if vals, err = values(args); err == nil {
			res, err = legacy.Exec(query, vals)
		}
	}
	end(err)
	return res, err
}

func (c *observedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, isCtx := c.Conn.(driver.QueryerContext)
	legacy, isLegacy := c.Conn.(driver.Queryer)
	if !isCtx && !isLegacy {
		return nil, driver.ErrSkip
	}
	ctx, end := c.o.StartQuery(ctx, OpQuery, query)
	var (
		rows driver.Rows
		err  error
	)
	if isCtx {
		rows, err = q.QueryContext(ctx, query, args)
	} else {
		var vals []driver.Value
		if vals, err = values(args); err == nil {
			rows, err = legacy.Query(query, vals)
		}
	}
	end(err)
	return rows, err
}

func (c *observedConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *observedConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *observedConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *observedConn) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := c.Conn.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

type observedStmt struct {
	driver.Stmt
	conn  driver.Conn
	o     Observer
	query string
}

var (
	_ driver.StmtExecContext   = (*observedStmt)(nil)
	_ driver.StmtQueryContext  = (*observedStmt)(nil)
	_ driver.NamedValueChecker = (*observedStmt)(nil)
)

func (s *observedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	ctx, end := s.o.StartQuery(ctx, OpExec, s.query)
	var (
		res driver.Result
		err error
	)
	if ex, ok := s.Stmt.(driver.StmtExecContext); ok {
		res, err = ex.ExecContext(ctx, args)
	} else {
		var vals []driver.Value
		if vals, err = values(args); err == nil {
			res, err = s.Stmt.Exec(vals)
		}
	}
	end(err)
	return res, err
}

func (s *observedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	ctx, end := s.o.StartQuery(ctx, OpQuery, s.query)
	var (
		rows driver.Rows
		err  error
	)
	if q, ok := s.Stmt.(driver.StmtQueryContext); ok {
		rows, err = q.QueryContext(ctx, args)
	} else {
		var vals []driver.Value
		if vals, err = values(args); err == nil {
			rows, err = s.Stmt.Query(vals)
		}
	}
	end(err)
	return rows, err
}

func (s *observedStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	if ch, ok := s.conn.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

// values is database/sql's conversion for drivers without named
// parameters.
func values(named []driver.NamedValue) ([]driver.Value, error) {
	out := make([]driver.Value, len(named))
	for i, nv := range named {
		if nv.Name != "" {
			return nil, errors.New("sql: driver does not support the use of Named Parameters")
		}
		out[i] = nv.Value
	}
	return out, nil
}
