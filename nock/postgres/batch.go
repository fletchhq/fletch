package postgres

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"

	"github.com/fletchhq/fletch/nock"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RunBatch implements nock.BatchRunner. It pipelines the statements on one
// pool connection, on the primary and outside a transaction, so n queries
// cost one round trip. Each statement is followed by its own Sync, so it
// runs in its own implicit transaction exactly as if it were sent alone:
// one statement's failure rolls back no other. pgx.Batch ends the whole
// batch with a single Sync instead, which would make it one transaction.
//
// Statements are already on the wire when one fails, so the ones after it
// still run; RunBatch returns the first error. A statement that cannot be
// prepared or encoded is not sent, nor is anything after it.
//
// A batch with more distinct statements than the per-connection cache holds
// is sent as several pipelines, each with at most that many, so preparing a
// later statement never evicts one the same pipeline still has to execute.
func (d *DB) RunBatch(ctx context.Context, stmts []nock.BatchStatement) error {
	conn, err := d.acquireConn(ctx, d.pool)
	if err != nil {
		return d.NormalizeError(err)
	}
	defer conn.Release()
	c := conn.Conn()
	cs := d.stmts.of(c)
	var first error
	for len(stmts) > 0 {
		sds, prepErr := cs.prepareChunk(ctx, c, stmts)
		stop, err := runPipeline(ctx, c, stmts[:len(sds)], sds)
		if err == nil {
			err = prepErr
		}
		if staleStatement(err) {
			cs.reset()
		}
		if first == nil {
			first = err
		}
		if stop || prepErr != nil {
			break
		}
		stmts = stmts[len(sds):]
	}
	return d.NormalizeError(first)
}

func (d *DB) acquireConn(ctx context.Context, pool *pgxpool.Pool) (*pgxpool.Conn, error) {
	if d.acquireTimeout <= 0 {
		return pool.Acquire(ctx)
	}
	actx, cancel := context.WithTimeout(ctx, d.acquireTimeout)
	defer cancel()
	return pool.Acquire(actx)
}

// runPipeline sends stmts in one pipeline and returns the first error. stop
// reports that statements after these must not be sent: one could not be
// encoded, or the connection failed.
func runPipeline(ctx context.Context, c *pgx.Conn, stmts []nock.BatchStatement, sds []*pgconn.StatementDescription) (stop bool, first error) {
	if len(stmts) == 0 {
		return false, nil
	}
	p := c.PgConn().StartPipeline(ctx)
	var eqb pgx.ExtendedQueryBuilder
	for i, st := range stmts {
		if err := eqb.Build(c.TypeMap(), sds[i], st.Args); err != nil {
			first = fmt.Errorf("postgres: batch statement %d: %w", i, err)
			stop = true
			stmts = stmts[:i]
			break
		}
		p.SendQueryStatement(sds[i], eqb.ParamValues, eqb.ParamFormats, slices.Clone(eqb.ResultFormats))
		p.SendPipelineSync()
	}
	if err := p.Flush(); err != nil {
		return true, err
	}
	for _, st := range stmts {
		res, err := p.GetResults()
		if err == nil {
			err = scanResult(c, res, st)
		} else if !errors.As(err, new(*pgconn.PgError)) {
			p.Close()
			return true, err
		}
		if first == nil {
			first = err
		}
		if _, err := p.GetResults(); err != nil {
			p.Close()
			return true, err
		}
	}
	if err := p.Close(); err != nil {
		if first == nil {
			first = err
		}
		return true, first
	}
	return stop, first
}

func scanResult(c *pgx.Conn, res any, st nock.BatchStatement) error {
	rr, ok := res.(*pgconn.ResultReader)
	if !ok {
		return fmt.Errorf("postgres: batch: unexpected pipeline result %T", res)
	}
	rows := pgx.RowsFromResultReader(c.TypeMap(), rr)
	defer rows.Close()
	s := &rowScanner{rows: rows}
	for rows.Next() {
		if err := st.Scan(s); err != nil {
			return err
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if st.Done != nil {
		return st.Done()
	}
	return nil
}

// staleStatement reports whether err means the server no longer has, or no
// longer matches, a statement this package prepared: after DISCARD ALL or a
// schema change.
func staleStatement(err error) bool {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return false
	}
	return pg.Code == "26000" || (pg.Code == "0A000" && pg.Message == "cached plan must not change result type")
}

const batchStatementsPerConn = 256

// stmtCache holds, per connection, the statements RunBatch prepared on it.
// A pooled connection is used by one goroutine at a time, so only the map of
// connections is shared.
type stmtCache struct{ conns sync.Map }

func (c *stmtCache) of(conn *pgx.Conn) *connStmts {
	if v, ok := c.conns.Load(conn); ok {
		return v.(*connStmts)
	}
	v, _ := c.conns.LoadOrStore(conn, &connStmts{bySQL: map[string]*list.Element{}})
	return v.(*connStmts)
}

func (c *stmtCache) forget(conn *pgx.Conn) { c.conns.Delete(conn) }

type connStmts struct {
	lru   list.List
	bySQL map[string]*list.Element
	next  uint64
}

// prepareChunk prepares the longest prefix of stmts that has at most
// batchStatementsPerConn distinct statements. The cache evicts least recently
// used first, so no statement of the prefix is evicted while preparing it.
// On a prepare error it returns the statements before the failing one.
func (cs *connStmts) prepareChunk(ctx context.Context, c *pgx.Conn, stmts []nock.BatchStatement) ([]*pgconn.StatementDescription, error) {
	sds := make([]*pgconn.StatementDescription, 0, min(len(stmts), batchStatementsPerConn))
	distinct := make(map[string]struct{}, min(len(stmts), batchStatementsPerConn))
	for _, st := range stmts {
		if _, ok := distinct[st.SQL]; !ok {
			if len(distinct) == batchStatementsPerConn {
				break
			}
			distinct[st.SQL] = struct{}{}
		}
		sd, err := cs.prepare(ctx, c, st.SQL)
		if err != nil {
			return sds, err
		}
		sds = append(sds, sd)
	}
	return sds, nil
}

func (cs *connStmts) prepare(ctx context.Context, c *pgx.Conn, sql string) (*pgconn.StatementDescription, error) {
	if e, ok := cs.bySQL[sql]; ok {
		cs.lru.MoveToFront(e)
		return e.Value.(*pgconn.StatementDescription), nil
	}
	if cs.lru.Len() >= batchStatementsPerConn {
		old := cs.lru.Back()
		sd := old.Value.(*pgconn.StatementDescription)
		if err := c.Deallocate(ctx, sd.Name); err != nil {
			return nil, err
		}
		cs.lru.Remove(old)
		delete(cs.bySQL, sd.SQL)
	}
	cs.next++
	sd, err := c.Prepare(ctx, "nock_batch_"+strconv.FormatUint(cs.next, 10), sql)
	if err != nil {
		return nil, err
	}
	cs.bySQL[sql] = cs.lru.PushFront(sd)
	return sd, nil
}

func (cs *connStmts) reset() {
	cs.lru.Init()
	clear(cs.bySQL)
}
