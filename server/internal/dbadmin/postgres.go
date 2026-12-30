package dbadmin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// postgres manages PostgreSQL as an administrator who isn't a superuser, which is all a managed server gives.
//
// Every statement but one runs in the administrator's own database. In an app's database that is read-only, the
// administrator's session would be read-only too, and couldn't undo it.
type postgres struct {
	Server
	o Options
}

const setRoleVersion = 160000 // the first that asks for SET ROLE

func (p *postgres) home() string {
	if p.Flavor == "" || p.Flavor == managed {
		return "defaultdb"
	}
	return "postgres"
}

func (p *postgres) in(ctx context.Context, database string, fn func(*pgx.Conn) error) error {
	// "require" encrypts and checks nothing: without a CA there is nothing to check against.
	at := url.URL{Scheme: "postgres", Host: net.JoinHostPort(p.Host, strconv.FormatInt(p.Port, 10)), Path: "/" + database, RawQuery: "sslmode=require"}
	c, err := pgx.ParseConfig(at.String())
	if err != nil {
		return err
	}
	if c.TLSConfig == nil || len(c.Fallbacks) > 0 { // pgx leaves TLS out for what looks like a local socket
		return errors.New("the database's address can't be used with TLS")
	}
	if p.CA != "" {
		if c.TLSConfig.VerifyConnection, err = signedBy(p.CA); err != nil {
			return err
		}
	}
	c.User, c.Password, c.ConnectTimeout = p.User, p.Password, connectTimeout
	conn, err := pgx.ConnectConfig(ctx, c)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	return fn(conn)
}

func (p *postgres) admin(ctx context.Context, fn func(*pgx.Conn) error) error {
	return p.in(ctx, p.home(), fn)
}

// each runs statements one after the other. None of them has text from outside: names come from the app's id, and the
// password is checked to be one of ours.
func each(ctx context.Context, c *pgx.Conn, statements ...string) error {
	for _, s := range statements {
		if _, err := c.Exec(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func exists(ctx context.Context, c *pgx.Conn, query, name string) (ok bool, err error) {
	err = c.QueryRow(ctx, "SELECT EXISTS ("+query+")", name).Scan(&ok)
	return ok, err
}

func (p *postgres) Create(ctx context.Context, app int64) (string, error) {
	n, password := Name(app), NewPassword()
	err := p.admin(ctx, func(c *pgx.Conn) error {
		if err := each(ctx, c, "REVOKE CONNECT, TEMP ON DATABASE "+p.home()+" FROM PUBLIC"); err != nil { // apps have no business there
			slog.WarnContext(ctx, "closing the administrator's database to apps failed", "error", err)
		}
		verb := "CREATE"
		if there, err := exists(ctx, c, "SELECT 1 FROM pg_roles WHERE rolname = $1", n); err != nil {
			return err
		} else if there {
			verb = "ALTER"
		}
		if err := each(ctx, c, fmt.Sprintf("%s ROLE %s LOGIN PASSWORD '%s' CONNECTION LIMIT %d", verb, n, password, p.o.PGConnections)); err != nil {
			return err
		}
		p.setRole(ctx, c, n)
		if there, err := exists(ctx, c, "SELECT 1 FROM pg_database WHERE datname = $1", n); err != nil {
			return err
		} else if !there {
			if err := each(ctx, c, "CREATE DATABASE "+n); err != nil { // it belongs to the administrator
				return err
			}
		}
		return each(ctx, c, "REVOKE ALL ON DATABASE "+n+" FROM PUBLIC", "GRANT CONNECT, TEMP ON DATABASE "+n+" TO "+n,
			fmt.Sprintf("ALTER ROLE %s SET statement_timeout = '%dms'", n, p.o.PGStatementMillis),
			fmt.Sprintf("ALTER ROLE %s SET idle_in_transaction_session_timeout = '%dms'", n, p.o.PGIdleMillis),
			"ALTER ROLE "+n+" SET search_path = 'public'")
	})
	if err == nil {
		err = p.in(ctx, n, func(c *pgx.Conn) error { return each(ctx, c, "ALTER SCHEMA public OWNER TO "+n) })
	}
	return password, failure("creating the database", app, password, err)
}

// setRole lets the administrator hand the schema to the app's role, which PostgreSQL 16 and later don't allow by themselves.
// DigitalOcean's administrator already can. If this fails, the statement that needs it says why.
func (p *postgres) setRole(ctx context.Context, c *pgx.Conn, n string) {
	if p.home() == "defaultdb" {
		return
	}
	var version int
	var can bool
	err := c.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&version)
	if err == nil && version >= setRoleVersion {
		if err = c.QueryRow(ctx, "SELECT pg_has_role(current_user, $1, 'SET')", n).Scan(&can); err == nil && !can {
			err = each(ctx, c, "GRANT "+n+" TO CURRENT_USER WITH INHERIT TRUE, SET TRUE")
		}
	}
	if err != nil {
		slog.WarnContext(ctx, "letting the administrator act for an app's role failed", "role", n, "error", err)
	}
}

func (p *postgres) Drop(ctx context.Context, app int64) error {
	n := Name(app)
	return failure("dropping the database", app, "", p.admin(ctx, func(c *pgx.Conn) error {
		return each(ctx, c, "DROP DATABASE IF EXISTS "+n+" WITH (FORCE)", "DROP ROLE IF EXISTS "+n)
	}))
}

func (p *postgres) SetPassword(ctx context.Context, app int64, password string) error {
	if err := plain(password); err != nil {
		return err
	}
	return failure("setting the database password", app, password, p.admin(ctx, func(c *pgx.Conn) error {
		return each(ctx, c, "ALTER ROLE "+Name(app)+" PASSWORD '"+password+"'")
	}))
}

func (p *postgres) SetConnections(ctx context.Context, app, limit int64) error {
	return failure("setting the connection limit", app, "", p.admin(ctx, func(c *pgx.Conn) error {
		return each(ctx, c, fmt.Sprintf("ALTER ROLE %s CONNECTION LIMIT %d", Name(app), limit))
	}))
}

func (p *postgres) Size(ctx context.Context, app int64) (n int64, err error) {
	return n, failure("measuring the database", app, "", p.admin(ctx, func(c *pgx.Conn) error {
		return c.QueryRow(ctx, "SELECT COALESCE(pg_database_size($1), 0)", Name(app)).Scan(&n)
	}))
}

// Freeze makes read-only the default. An app that knows how can still write, so locked takes away its right to connect.
func (p *postgres) Freeze(ctx context.Context, app int64, _ string, locked bool) (e *Ended, err error) {
	n := Name(app)
	return e, failure("making the database read-only", app, "", p.admin(ctx, func(c *pgx.Conn) error {
		connect := "GRANT CONNECT ON DATABASE " + n + " TO " + n // it may have been locked, and is below that limit again
		if locked {
			connect = "REVOKE CONNECT ON DATABASE " + n + " FROM " + n
		}
		if err := each(ctx, c, "ALTER DATABASE "+n+" SET default_transaction_read_only = on", connect); err != nil {
			return err
		}
		e = &Ended{Path: "pg"}
		if err := c.QueryRow(ctx, "SELECT COUNT(*), COUNT(*) FILTER (WHERE ended) FROM (SELECT pg_terminate_backend(pid) AS ended FROM pg_stat_activity "+
			"WHERE usename = $1 AND pid <> pg_backend_pid()) s", n).Scan(&e.Listed, &e.Killed); err != nil {
			slog.WarnContext(ctx, "ending an app's database sessions failed", "app", app, "error", err)
			e.ListFailed = true
		}
		e.Failed = e.Listed - e.Killed
		return nil
	}))
}

func (p *postgres) Unfreeze(ctx context.Context, app int64) error {
	n := Name(app)
	return failure("making the database writable", app, "", p.admin(ctx, func(c *pgx.Conn) error {
		return each(ctx, c, "GRANT CONNECT ON DATABASE "+n+" TO "+n, "ALTER DATABASE "+n+" SET default_transaction_read_only = off")
	}))
}

func (p *postgres) Health(ctx context.Context) (*Health, error) {
	h := &Health{}
	err := p.admin(ctx, func(c *pgx.Conn) error {
		return c.QueryRow(ctx, "SELECT (SELECT COUNT(*) FROM pg_stat_activity WHERE backend_type = 'client backend'), "+
			"(SELECT COUNT(*) FROM pg_stat_activity WHERE backend_type = 'client backend' AND state = 'active'), current_setting('max_connections')::int, "+
			`(SELECT COALESCE(SUM(pg_database_size(datname)), 0)::bigint FROM pg_database WHERE datname LIKE 'app\_%'), `+
			"EXTRACT(epoch FROM now() - pg_postmaster_start_time())::bigint").Scan(&h.Connected, &h.Running, &h.MaxConnections, &h.DataBytes, &h.UptimeSeconds)
	})
	h.MostConnected = h.Connected
	return h, err
}

func (p *postgres) Ping(ctx context.Context) error {
	return p.admin(ctx, func(c *pgx.Conn) error { return c.Ping(ctx) })
}
