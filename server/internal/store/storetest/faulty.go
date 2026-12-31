package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"

	"modernc.org/sqlite"

	"github.com/seaburr/picopaas/server/internal/store"
)

// ErrInjected is what a statement fails with on a database that Faulty opened. No text of it may reach a user.
var ErrInjected = errors.New("injected failure: secret-looking detail")

// Faulty opens the SQLite file at path with one connection that fails one chosen statement: left counts down to it, and stays
// above 0 if it isn't reached. Start below 0 for none.
func Faulty(path string, left *int) *store.DB {
	db := store.Wrap(sql.OpenDB(faulty{path, left}), store.SQLite)
	db.RawForTests().SetMaxOpenConns(1)
	return db
}

type faulty struct {
	path string
	left *int
}

func (f faulty) Driver() driver.Driver { return &sqlite.Driver{} }
func (f faulty) Connect(context.Context) (driver.Conn, error) {
	c, err := (&sqlite.Driver{}).Open(f.path + "?_pragma=synchronous(0)")
	return faultyConn{c, f.left}, err
}

type faultyConn struct {
	driver.Conn
	left *int
}

func (c faultyConn) trip() error {
	*c.left--
	if *c.left == 0 {
		return ErrInjected
	}
	return nil
}

func (c faultyConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.trip(); err != nil {
		return nil, err
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c faultyConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.trip(); err != nil {
		return nil, err
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c faultyConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
}
