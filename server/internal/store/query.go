package store

import (
	"context"
	"database/sql"
)

// literal is the text of a query. The type is what keeps SQL injection out: other packages can't name it, and Go converts
// only constants to it by itself. So a query is constants, joined with pieces made here (In, ForUpdate); one with a
// string from a request in it doesn't compile. Values go in as ? arguments. TestQueriesAreConstant proves it.
type literal string

// SQL starts a query that is put together in steps.
func SQL(q literal) literal { return q }

// Q runs queries: the database itself, or a transaction.
type Q interface {
	ExecContext(ctx context.Context, q literal, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, q literal, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q literal, args ...any) *sql.Row
}

func (db *DB) ExecContext(ctx context.Context, q literal, args ...any) (sql.Result, error) {
	return db.raw.ExecContext(ctx, string(q), args...)
}
func (db *DB) QueryContext(ctx context.Context, q literal, args ...any) (*sql.Rows, error) {
	return db.raw.QueryContext(ctx, string(q), args...)
}
func (db *DB) QueryRowContext(ctx context.Context, q literal, args ...any) *sql.Row {
	return db.raw.QueryRowContext(ctx, string(q), args...)
}

// Tx is an open transaction. DB.Tx commits it or rolls it back.
type Tx struct{ raw *sql.Tx }

func (tx *Tx) ExecContext(ctx context.Context, q literal, args ...any) (sql.Result, error) {
	return tx.raw.ExecContext(ctx, string(q), args...)
}
func (tx *Tx) QueryContext(ctx context.Context, q literal, args ...any) (*sql.Rows, error) {
	return tx.raw.QueryContext(ctx, string(q), args...)
}
func (tx *Tx) QueryRowContext(ctx context.Context, q literal, args ...any) *sql.Row {
	return tx.raw.QueryRowContext(ctx, string(q), args...)
}

// Wrap makes a DB from an open handle.
func Wrap(raw *sql.DB, d Dialect) *DB { return &DB{raw: raw, Dialect: d} }

// RawForTests is the plain handle, which takes any string. TestQueriesAreConstant fails when anything but a test uses it.
func (db *DB) RawForTests() *sql.DB { return db.raw }

// Close closes every connection.
func (db *DB) Close() error { return db.raw.Close() }
