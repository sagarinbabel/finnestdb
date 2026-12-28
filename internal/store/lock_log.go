package store

import (
	"context"
	"database/sql/driver"
	"log"

	"github.com/mattn/go-sqlite3"
)

// Observe lock failures where SQLite returns them, before store methods or
// HTTP handlers translate them. Never log the query, arguments, or error
// text (even a table name can be present). Leave retry policy to SQLite.
func logLock(op string, err error) error {
	if e, ok := err.(sqlite3.Error); ok {
		switch e.Code {
		case sqlite3.ErrBusy:
			log.Printf("store: database is locked (SQLITE_BUSY, code=%d, op=%s)", e.ExtendedCode, op)
		case sqlite3.ErrLocked:
			log.Printf("store: database is locked (SQLITE_LOCKED, code=%d, op=%s)", e.ExtendedCode, op)
		}
	}
	return err
}

// database/sql calls the context methods even for Exec, Query and Begin.
// Embed the SQLite types so their other methods, including column metadata
// and registered functions, stay available.
type lockLogDriver struct{}
type lockLogConn struct{ *sqlite3.SQLiteConn }
type lockLogTx struct{ driver.Tx }
type lockLogStmt struct{ *sqlite3.SQLiteStmt }
type lockLogRows struct{ *sqlite3.SQLiteRows }

func (lockLogDriver) Open(dsn string) (driver.Conn, error) {
	c, err := storeDriver.Open(dsn)
	if err != nil {
		return nil, logLock("open", err)
	}
	return lockLogConn{c.(*sqlite3.SQLiteConn)}, nil
}

func (c lockLogConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.SQLiteConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, logLock("begin", err)
	}
	return lockLogTx{tx}, nil
}

func (t lockLogTx) Commit() error { return logLock("commit", t.Tx.Commit()) }

func (c lockLogConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	r, err := c.SQLiteConn.ExecContext(ctx, q, args)
	return r, logLock("exec", err)
}

func (c lockLogConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	return logQueryLock(c.SQLiteConn.QueryContext(ctx, q, args))
}

func (c lockLogConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	s, err := c.SQLiteConn.PrepareContext(ctx, q)
	if err != nil {
		return nil, logLock("prepare", err)
	}
	return lockLogStmt{s.(*sqlite3.SQLiteStmt)}, nil
}

func (s lockLogStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	r, err := s.SQLiteStmt.ExecContext(ctx, args)
	return r, logLock("exec", err)
}

func (s lockLogStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return logQueryLock(s.SQLiteStmt.QueryContext(ctx, args))
}

func logQueryLock(rows driver.Rows, err error) (driver.Rows, error) {
	if err != nil {
		return nil, logLock("query", err)
	}
	return lockLogRows{rows.(*sqlite3.SQLiteRows)}, nil
}

// SQLite may not actually touch the database until the first Next.
func (r lockLogRows) Next(dest []driver.Value) error {
	return logLock("next", r.SQLiteRows.Next(dest))
}
