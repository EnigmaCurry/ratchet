package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log"
	"time"

	"modernc.org/sqlite"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// busyPragma is the parameter for the busy_timeout in the data source name of every
// connection.
var busyPragma = fmt.Sprintf("_pragma=busy_timeout(%d)", model.StoreBusyTimeout.Milliseconds())

// slowWrite is after how long a write that has not finished is logged. A variable so
// that tests need not wait.
var slowWrite = 5 * time.Second

// openLogged is sql.Open of the database dsn, with a line in the log for each write that
// takes longer than slowWrite: the server answers nothing that needs the database then,
// and nothing else would say why.
func openLogged(dsn string) (*sql.DB, error) {
	c, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector{c}), nil
}

type connector struct{ driver.Connector }

func (c connector) Connect(ctx context.Context) (driver.Conn, error) {
	dc, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	sc, ok := dc.(sqliteConn)
	if !ok {
		dc.Close()
		return nil, fmt.Errorf("store: the SQLite driver's %T lacks a method", dc)
	}
	return conn{sc}, nil
}

// sqliteConn is all of the driver's connection that database/sql uses.
type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type conn struct{ sqliteConn }

func (c conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if !opts.ReadOnly {
		defer logSlowWrite()()
	}
	return c.sqliteConn.BeginTx(ctx, opts)
}

func (c conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	defer logSlowWrite()()
	return c.sqliteConn.ExecContext(ctx, query, args)
}

// logSlowWrite is called when a write begins, and what it returns when it ends.
func logSlowWrite() func() {
	began := time.Now()
	t := time.AfterFunc(slowWrite, func() {
		log.Printf("ratchet [WARN] store: a database write has not finished after %v; another process may be writing, such as a ratchet command or a server (it waits up to %v)", slowWrite, model.StoreBusyTimeout)
	})
	return func() {
		if !t.Stop() {
			log.Printf("ratchet: store: that database write ended after %v", time.Since(began).Round(100*time.Millisecond))
		}
	}
}
