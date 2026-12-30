package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"hash/fnv"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Everything that differs between the databases is in this file. Queries are written once, in this common form:
//
//   - ? for a value, and `key` in backticks for a column whose name is a keyword. PostgreSQL gets $1 and "key".
//   - TRUE and FALSE for booleans, never 1 and 0.
//   - Insert for a new row's id, ForUpdate for a row lock, TryLock for a named lock.

// Dialect is the kind of database.
type Dialect int

const (
	MySQL Dialect = iota // production
	Postgres
	SQLite // dev and tests
)

// ForUpdate ends a SELECT that locks its rows until the transaction ends. SQLite has one writer and needs none.
func (db *DB) ForUpdate() literal {
	if db.Dialect == SQLite {
		return ""
	}
	return " FOR UPDATE"
}

// Insert runs one INSERT and returns the new row's id.
func (db *DB) Insert(ctx context.Context, q Q, query literal, args ...any) (id int64, err error) {
	if db.Dialect == MySQL { // it has no RETURNING
		r, err := q.ExecContext(ctx, query, args...)
		if err != nil {
			return 0, err
		}
		return r.LastInsertId()
	}
	err = q.QueryRowContext(ctx, query+" RETURNING id", args...).Scan(&id)
	return id, err
}

// openPostgres connects with a driver that translates the common form.
func openPostgres(u *url.URL) (*DB, error) {
	ca, err := trust(u)
	if err != nil {
		return nil, err
	}
	pg, q := *u, u.Query()
	q.Del("ssl_ca")
	if ca != nil {
		q.Set("sslmode", "disable") // replaced by ca below; the default would add a fallback without TLS
	}
	pg.Scheme, pg.RawQuery = "postgres", q.Encode()
	c, err := pgx.ParseConfig(pg.String())
	if err != nil {
		return nil, errBadURL
	}
	if ca != nil {
		c.TLSConfig = ca
	}
	if c.ConnectTimeout == 0 {
		c.ConnectTimeout = 10 * time.Second
	}
	c.RuntimeParams["timezone"] = "UTC"
	return Wrap(sql.OpenDB(pgConnector{stdlib.GetConnector(*c)}), Postgres), nil
}

type pgConnector struct{ driver.Connector }

func (c pgConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return pgConn{conn.(*stdlib.Conn)}, nil
}

// pgConn is pgx's connection; these are all the methods that take a query.
type pgConn struct{ *stdlib.Conn }

func (c pgConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.QueryContext(ctx, translate(q), args)
}
func (c pgConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.ExecContext(ctx, translate(q), args)
}
func (c pgConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	return c.Conn.PrepareContext(ctx, translate(q))
}
func (c pgConn) Prepare(q string) (driver.Stmt, error) { return c.Conn.Prepare(translate(q)) }

// translate turns the common form into PostgreSQL's. Text in single quotes stays as it is.
func translate(q string) string {
	if !strings.ContainsAny(q, "?`") {
		return q
	}
	var b strings.Builder
	n, quoted := 0, false
	for i := range len(q) {
		switch c := q[i]; {
		case c == '\'':
			quoted = !quoted
			b.WriteByte(c)
		case c == '?' && !quoted:
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
		case c == '`' && !quoted:
			b.WriteByte('"')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Lock is a named lock that one process at a time can hold. It belongs to a connection: when the process or the
// connection dies, the database frees it.
type Lock struct {
	conn *sql.Conn
	held string
	args []any
}

// TryLock takes the named lock, or returns nil, nil when another process has it. On MySQL it's the same lock the Python
// server takes, so the two never both run the reconciler. SQLite serves one process and always gives the lock.
func (db *DB) TryLock(ctx context.Context, name string) (*Lock, error) {
	if db.Dialect == SQLite {
		return &Lock{}, nil
	}
	conn, err := db.raw.Conn(ctx)
	if err != nil {
		return nil, err
	}
	l := &Lock{conn: conn, held: "SELECT IS_USED_LOCK(?) = CONNECTION_ID()", args: []any{name}}
	take, arg := "SELECT GET_LOCK(?, 0) = 1", any(name)
	if db.Dialect == Postgres { // advisory locks have numbers, not names
		h := fnv.New64a()
		h.Write([]byte(name))
		id := h.Sum64()
		take, arg = "SELECT pg_try_advisory_lock(?)", int64(id)
		l.held = "SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND granted AND pid = pg_backend_pid() AND objsubid = 1 " +
			"AND classid::bigint = ? AND objid::bigint = ?)"
		l.args = []any{int64(id >> 32), int64(id & 0xffffffff)}
	}
	var ok sql.NullBool
	if err := conn.QueryRowContext(ctx, take, arg).Scan(&ok); err != nil || !ok.Bool {
		l.Release()
		return nil, err
	}
	return l, nil
}

// Held asks the database whether the lock is still ours. Ask before each piece of work that must not run twice.
func (l *Lock) Held(ctx context.Context) bool {
	if l.conn == nil {
		return true
	}
	var ok sql.NullBool
	return l.conn.QueryRowContext(ctx, l.held, l.args...).Scan(&ok) == nil && ok.Bool
}

// Release frees the lock by closing its connection for good, whatever state it's in.
func (l *Lock) Release() {
	if l.conn != nil {
		_ = l.conn.Raw(func(any) error { return driver.ErrBadConn }) // tells database/sql not to put it back in the pool
		_ = l.conn.Close()
	}
}
