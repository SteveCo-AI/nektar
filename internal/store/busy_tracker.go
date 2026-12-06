package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"sync/atomic"

	sqlite "modernc.org/sqlite"
)

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func openTrackedSQLite(dsn string, busyCounter *atomic.Uint64) (*sql.DB, error) {
	drv := &sqlite.Driver{}
	return sql.OpenDB(&busyConnector{drv: drv, dsn: dsn, counter: busyCounter}), nil
}

type busyConnector struct {
	drv     driver.Driver
	dsn     string
	counter *atomic.Uint64
}

func (c *busyConnector) Connect(_ context.Context) (driver.Conn, error) {
	raw, err := c.drv.Open(c.dsn)
	if err != nil {
		c.observe(err)
		return nil, err
	}
	return &busyConn{Conn: raw, observe: c.observe}, nil
}

func (c *busyConnector) Driver() driver.Driver { return c.drv }

func (c *busyConnector) observe(err error) {
	if c.counter != nil && isSQLiteBusyErr(err) {
		c.counter.Add(1)
	}
}

type busyConn struct {
	driver.Conn
	observe func(error)
}

func (c *busyConn) Prepare(query string) (driver.Stmt, error) {
	st, err := c.Conn.Prepare(query)
	if err != nil {
		c.observe(err)
		return nil, err
	}
	return &busyStmt{Stmt: st, observe: c.observe}, nil
}

func (c *busyConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err := pc.PrepareContext(ctx, query)
		if err != nil {
			c.observe(err)
			return nil, err
		}
		return &busyStmt{Stmt: st, observe: c.observe}, nil
	}
	return c.Prepare(query)
}

func (c *busyConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	ec, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	res, err := ec.ExecContext(ctx, query, args)
	if err != nil {
		c.observe(err)
	}
	return res, err
}

func (c *busyConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := qc.QueryContext(ctx, query, args)
	if err != nil {
		c.observe(err)
	}
	return rows, err
}

func (c *busyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		tx, err := bt.BeginTx(ctx, opts)
		if err != nil {
			c.observe(err)
			return nil, err
		}
		return &busyTx{tx: tx, observe: c.observe}, nil
	}
	tx, err := c.Conn.Begin() //nolint:staticcheck // fallback only when driver lacks ConnBeginTx
	if err != nil {
		c.observe(err)
		return nil, err
	}
	return &busyTx{tx: tx, observe: c.observe}, nil
}

func (c *busyConn) CheckNamedValue(nv *driver.NamedValue) error {
	if nvc, ok := c.Conn.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (c *busyConn) ResetSession(ctx context.Context) error {
	if sr, ok := c.Conn.(driver.SessionResetter); ok {
		return sr.ResetSession(ctx)
	}
	return nil
}

func (c *busyConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

type busyStmt struct {
	driver.Stmt
	observe func(error)
}

func (s *busyStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	sc, ok := s.Stmt.(driver.StmtExecContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	res, err := sc.ExecContext(ctx, args)
	if err != nil {
		s.observe(err)
	}
	return res, err
}

func (s *busyStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	sc, ok := s.Stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := sc.QueryContext(ctx, args)
	if err != nil {
		s.observe(err)
	}
	return rows, err
}

type busyTx struct {
	tx      driver.Tx
	observe func(error)
}

func (t *busyTx) Commit() error {
	err := t.tx.Commit()
	if err != nil {
		t.observe(err)
	}
	return err
}

func (t *busyTx) Rollback() error {
	err := t.tx.Rollback()
	if err != nil {
		t.observe(err)
	}
	return err
}
