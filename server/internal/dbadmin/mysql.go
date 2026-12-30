package dbadmin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"

	driver "github.com/go-sql-driver/mysql"
)

type mysql struct {
	Server
	o Options
}

// A frozen app can still read, and delete to get below its limit.
const writeRights = "INSERT, UPDATE, CREATE, ALTER"

const noSuchThread = 1094

func (m *mysql) as(ctx context.Context, user, password string, fn func(*sql.Conn) error) error {
	c := driver.NewConfig()
	c.Net, c.Addr = "tcp", net.JoinHostPort(m.Host, strconv.FormatInt(m.Port, 10))
	c.User, c.Passwd, c.Timeout = user, password, connectTimeout
	c.InterpolateParams = true // CREATE USER and KILL can't be prepared
	if m.o.MySQLCA != "" {
		t, err := trustFile(m.o.MySQLCA, m.Host)
		if err != nil {
			return err
		}
		c.TLS = t
	}
	k, err := driver.NewConnector(c)
	if err != nil {
		return err
	}
	db := sql.OpenDB(k)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(conn)
}

func (m *mysql) admin(ctx context.Context, fn func(*sql.Conn) error) error {
	return m.as(ctx, m.User, m.Password, fn)
}

// all runs statements one after the other. None of them has text from outside: names come from the app's id.
func all(ctx context.Context, c *sql.Conn, statements ...string) error {
	for _, s := range statements {
		if _, err := c.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func (m *mysql) Create(ctx context.Context, app int64) (string, error) {
	n, password := Name(app), NewPassword()
	return password, failure("creating the database", app, password, m.admin(ctx, func(c *sql.Conn) error {
		if m.o.Procedures {
			_, err := c.ExecContext(ctx, "CALL picopaas_ops.provision_app(?, ?)", app, password)
			return err
		}
		if err := all(ctx, c, "CREATE DATABASE IF NOT EXISTS `"+n+"`", "DROP USER IF EXISTS '"+n+"'@'%'"); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, fmt.Sprintf("CREATE USER '%s'@'%%' IDENTIFIED BY ? WITH MAX_USER_CONNECTIONS %d", n, m.o.MySQLConnections), password); err != nil {
			return err
		}
		return all(ctx, c, "GRANT ALL ON `"+n+"`.* TO '"+n+"'@'%'", "FLUSH PRIVILEGES")
	}))
}

func (m *mysql) Drop(ctx context.Context, app int64) error {
	n := Name(app)
	return failure("dropping the database", app, "", m.admin(ctx, func(c *sql.Conn) error {
		if m.o.Procedures {
			_, err := c.ExecContext(ctx, "CALL picopaas_ops.drop_app(?)", app)
			return err
		}
		return all(ctx, c, "DROP DATABASE IF EXISTS `"+n+"`", "DROP USER IF EXISTS '"+n+"'@'%'", "FLUSH PRIVILEGES")
	}))
}

func (m *mysql) SetPassword(ctx context.Context, app int64, password string) error {
	if err := plain(password); err != nil {
		return err
	}
	return failure("setting the database password", app, password, m.admin(ctx, func(c *sql.Conn) error {
		if m.o.Procedures {
			_, err := c.ExecContext(ctx, "CALL picopaas_ops.set_app_password(?, ?)", app, password)
			return err
		}
		if _, err := c.ExecContext(ctx, "ALTER USER '"+Name(app)+"'@'%' IDENTIFIED BY ?", password); err != nil {
			return err
		}
		return all(ctx, c, "FLUSH PRIVILEGES")
	}))
}

func (m *mysql) SetConnections(ctx context.Context, app, limit int64) error {
	if m.o.Procedures { // the procedure that created the user set it
		return nil
	}
	return failure("setting the connection limit", app, "", m.admin(ctx, func(c *sql.Conn) error {
		return all(ctx, c, fmt.Sprintf("ALTER USER '%s'@'%%' WITH MAX_USER_CONNECTIONS %d", Name(app), limit))
	}))
}

// fresh makes the sizes current. MySQL caches them for a day.
const fresh = "SET SESSION information_schema_stats_expiry = 0"

func (m *mysql) Size(ctx context.Context, app int64) (n int64, err error) {
	return n, failure("measuring the database", app, "", m.admin(ctx, func(c *sql.Conn) error {
		if m.o.Procedures {
			return c.QueryRowContext(ctx, "CALL picopaas_ops.app_size(?)", app).Scan(&n)
		}
		if err := all(ctx, c, fresh); err != nil {
			return err
		}
		return c.QueryRowContext(ctx, "SELECT COALESCE(SUM(data_length + index_length), 0) FROM information_schema.TABLES WHERE table_schema = ?", Name(app)).Scan(&n)
	}))
}

func (m *mysql) Freeze(ctx context.Context, app int64, password string, _ bool) (e *Ended, err error) {
	n := Name(app)
	return e, failure("making the database read-only", app, password, m.admin(ctx, func(c *sql.Conn) error {
		var err error
		if m.o.Procedures {
			_, err = c.ExecContext(ctx, "CALL picopaas_ops.set_app_read_only(?, 1)", app)
		} else {
			err = all(ctx, c, "REVOKE "+writeRights+" ON `"+n+"`.* FROM '"+n+"'@'%'")
		}
		if err != nil {
			return err
		}
		// A user may always end its own sessions. A managed server's administrator may not even be allowed to.
		if e = m.endAsApp(ctx, app, password); e != nil {
			return nil
		}
		e = &Ended{Path: "admin"}
		if m.o.Procedures {
			e.Path = "admin-proc"
			if err := c.QueryRowContext(ctx, "CALL picopaas_ops.kill_app_sessions(?)", app).Scan(&e.Killed); err != nil {
				slog.WarnContext(ctx, "ending an app's database sessions failed", "app", app, "error", err)
				e.ListFailed = true
			}
			e.Listed = e.Killed
			return nil
		}
		end(ctx, c, e, app, "SELECT id FROM information_schema.PROCESSLIST WHERE user = ?", n)
		return nil
	}))
}

// endAsApp ends the app's sessions as the app itself. It returns nil if that didn't work completely.
func (m *mysql) endAsApp(ctx context.Context, app int64, password string) *Ended {
	if password == "" {
		return nil
	}
	e := &Ended{Path: "app-user"}
	err := m.as(ctx, Name(app), password, func(c *sql.Conn) error {
		end(ctx, c, e, app, "SELECT id FROM information_schema.PROCESSLIST WHERE id <> CONNECTION_ID()") // without more rights: its own
		return nil
	})
	if err != nil { // it may have as many connections open as it is allowed
		slog.WarnContext(ctx, "signing in as an app to end its database sessions failed", "app", app, "error", failure("signing in", app, password, err))
		return nil
	}
	if e.Failed > 0 || e.ListFailed {
		return nil
	}
	return e
}

func end(ctx context.Context, c *sql.Conn, e *Ended, app int64, list string, args ...any) {
	var ids []int64
	rows, err := c.QueryContext(ctx, list, args...)
	if err == nil {
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				break
			}
			ids = append(ids, id)
		}
		err = errors.Join(err, rows.Close(), rows.Err())
	}
	if err != nil {
		slog.WarnContext(ctx, "listing an app's database sessions failed", "app", app, "path", e.Path, "error", err)
		e.ListFailed = true
		return
	}
	e.Listed = int64(len(ids))
	for _, id := range ids {
		_, err := c.ExecContext(ctx, "KILL ?", id)
		if my, ok := errors.AsType[*driver.MySQLError](err); err == nil || ok && my.Number == noSuchThread { // it ended by itself
			e.Killed++
			continue
		}
		e.Failed++
		slog.WarnContext(ctx, "ending a database session failed", "app", app, "path", e.Path, "error", err)
	}
}

func (m *mysql) Unfreeze(ctx context.Context, app int64) error {
	n := Name(app)
	return failure("making the database writable", app, "", m.admin(ctx, func(c *sql.Conn) error {
		if m.o.Procedures {
			_, err := c.ExecContext(ctx, "CALL picopaas_ops.set_app_read_only(?, 0)", app)
			return err
		}
		return all(ctx, c, "GRANT "+writeRights+" ON `"+n+"`.* TO '"+n+"'@'%'")
	}))
}

func (m *mysql) Health(ctx context.Context) (*Health, error) {
	h := &Health{}
	return h, m.admin(ctx, func(c *sql.Conn) error {
		for variable, to := range map[string]*int64{"Threads_connected": &h.Connected, "Threads_running": &h.Running, "Max_used_connections": &h.MostConnected, "Uptime": &h.UptimeSeconds} {
			var key string
			if err := c.QueryRowContext(ctx, "SHOW GLOBAL STATUS WHERE Variable_name = ?", variable).Scan(&key, to); err != nil {
				return err
			}
		}
		if err := all(ctx, c, fresh); err != nil {
			return err
		}
		return c.QueryRowContext(ctx, "SELECT @@max_connections, (SELECT COALESCE(SUM(data_length + index_length), 0) FROM information_schema.TABLES)").Scan(&h.MaxConnections, &h.DataBytes)
	})
}

func (m *mysql) Ping(ctx context.Context) error {
	return m.admin(ctx, func(c *sql.Conn) error { return c.PingContext(ctx) })
}
