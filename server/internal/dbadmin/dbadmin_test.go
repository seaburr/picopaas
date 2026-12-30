package dbadmin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

var ctx = context.Background()

// A target is a real server. server/test.sh starts them: MySQL in TEST_DATABASE_URL, and the PostgreSQL of
// scripts/dev/postgres-up.sh, which is as strict as a managed one, in POSTGRES_ADMIN_URL.
type target struct {
	name string
	Admin
	open func(t *testing.T, app int64, password, database string) (*sql.DB, error) // signs in as an app
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func server(t *testing.T, raw string) (Server, bool) {
	u, err := url.Parse(raw)
	must(t, err)
	port, _ := strconv.ParseInt(u.Port(), 10, 64)
	password, _ := u.User.Password()
	return Server{Host: u.Hostname(), Port: port, User: u.User.Username(), Password: password}, strings.HasPrefix(u.Scheme, "mysql")
}

func targets(t *testing.T) (out []target) {
	limits := Options{MySQLConnections: 10, PGConnections: 5, PGStatementMillis: 60000, PGIdleMillis: 61000}
	if raw := os.Getenv("TEST_DATABASE_URL"); raw != "" {
		if s, my := server(t, raw); my {
			addr := net.JoinHostPort(s.Host, strconv.FormatInt(s.Port, 10))
			open := func(_ *testing.T, app int64, password, database string) (*sql.DB, error) {
				db, err := sql.Open("mysql", Name(app)+":"+password+"@tcp("+addr+")/"+database)
				must(t, err)
				return db, db.Ping()
			}
			root, err := sql.Open("mysql", s.User+":"+s.Password+"@tcp("+addr+")/")
			must(t, err)
			defer root.Close()
			password := NewPassword()
			for _, q := range procedures(t, password) {
				if _, err := root.Exec(q); err != nil {
					t.Fatalf("%v in %.80s", err, q)
				}
			}
			out = append(out, target{"mysql", limits.For(s), open})
			narrow := s
			narrow.User, narrow.Password, limits.Procedures = "picopaas_admin", password, true
			out = append(out, target{"mysql in the cluster", limits.For(narrow), open})
			limits.Procedures = false
		}
	}
	if raw := os.Getenv("POSTGRES_ADMIN_URL"); raw != "" {
		s, _ := server(t, raw)
		ca, err := os.ReadFile(os.Getenv("POSTGRES_TEST_CA_FILE"))
		must(t, err)
		s.Engine, s.Flavor, s.CA = "pg", "self-managed", string(ca)
		out = append(out, target{"postgresql", limits.For(s), func(t *testing.T, app int64, password, database string) (*sql.DB, error) {
			c, err := pgx.ParseConfig("postgres://" + s.Host + ":" + strconv.FormatInt(s.Port, 10) + "/" + database + "?sslmode=require")
			must(t, err)
			c.User, c.Password = Name(app), password
			db := stdlib.OpenDB(*c)
			return db, db.Ping()
		}})
	}
	if len(out) == 0 {
		t.Skip("needs a database server; server/test.sh starts them")
	}
	return out
}

// procedures returns what the platform's own MySQL runs at its first start, so the test uses the real ones.
func procedures(t *testing.T, password string) (out []string) {
	yaml, err := os.ReadFile("../../../deploy/mysql/statefulset.yaml")
	must(t, err)
	_, text, _ := strings.Cut(string(yaml), "<<'OPS'\n")
	text, _, ok := strings.Cut(text, "\n    OPS\n")
	if !ok {
		t.Fatal("deploy/mysql/statefulset.yaml has no procedures any more")
	}
	out = append(out, "DROP USER IF EXISTS 'picopaas_admin'@'%'", "CREATE USER 'picopaas_admin'@'%' IDENTIFIED BY '"+password+"'")
	head, rest, _ := strings.Cut(text, "DELIMITER $$")
	body, grants, _ := strings.Cut(rest, "DELIMITER ;")
	for _, part := range [][2]string{{head, ";"}, {body, "$$"}} {
		for q := range strings.SplitSeq(part[0], part[1]) {
			if strings.TrimSpace(q) != "" {
				out = append(out, q)
			}
		}
	}
	for q := range strings.SplitSeq(grants, ";") {
		if strings.TrimSpace(q) != "" {
			out = append(out, q)
		}
	}
	return out
}

// newApp returns an id that no other test uses and removes its database at the end.
func newApp(t *testing.T, a Admin) int64 {
	id := 1_000_000 + rand.Int64N(1_000_000_000)
	t.Cleanup(func() { must(t, a.Drop(ctx, id)) })
	return id
}

func TestApps(t *testing.T) {
	for _, s := range targets(t) {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			a, b := newApp(t, s), newApp(t, s)
			password, err := s.Create(ctx, a)
			must(t, err)
			other, err := s.Create(ctx, b)
			must(t, err)
			db, err := s.open(t, a, password, Name(a))
			must(t, err)
			defer func() { db.Close() }()
			run := func(q string) error { _, err := db.Exec(q); return err }
			must(t, run("CREATE TABLE t (id INT PRIMARY KEY, v TEXT)"))
			for i := range 40 {
				must(t, run("INSERT INTO t VALUES ("+strconv.Itoa(i)+", '"+strings.Repeat("x", 4000)+"')"))
			}
			if strings.HasPrefix(s.name, "mysql") { // it updates the sizes a moment later by itself
				must(t, run("ANALYZE TABLE t"))
			}
			if n, err := s.Size(ctx, a); err != nil || n < 100_000 {
				t.Errorf("size %d, %v", n, err)
			}
			if x, err := s.open(t, a, password, Name(b)); err == nil {
				x.Close()
				t.Error("an app got into another's database")
			}

			// Frozen: an open session can't go on writing, a new one can read, and later all is as before.
			e, err := s.Freeze(ctx, a, password, false)
			if err != nil || !e.Sure() || e.Killed < 1 {
				t.Fatalf("freeze: %+v, %v", e, err)
			}
			db.Close()
			db, err = s.open(t, a, password, Name(a))
			must(t, err)
			if err := run("INSERT INTO t VALUES (100, 'x')"); err == nil {
				t.Error("a frozen app wrote")
			}
			var n int
			if err := db.QueryRow("SELECT COUNT(*) FROM t").Scan(&n); err != nil || n != 40 {
				t.Errorf("a frozen app read %d rows, %v", n, err)
			}
			must(t, s.Unfreeze(ctx, a))
			db.Close()
			db, err = s.open(t, a, password, Name(a))
			must(t, err)
			must(t, run("INSERT INTO t VALUES (100, 'x')"))

			// Without the app's password the administrator ends the sessions.
			if e, err := s.Freeze(ctx, a, "", false); err != nil || e.Path == "app-user" || e.Killed < 1 || !e.Sure() {
				t.Errorf("freeze without the password: %+v, %v", e, err)
			}
			must(t, s.Unfreeze(ctx, a))

			next := NewPassword()
			must(t, s.SetPassword(ctx, a, next))
			if x, err := s.open(t, a, password, Name(a)); err == nil {
				x.Close()
				t.Error("the old password still works")
			}
			db.Close()
			db, err = s.open(t, a, next, Name(a))
			must(t, err)
			must(t, run("INSERT INTO t VALUES (101, 'x')"))

			// Creating it again, after a failure in between, keeps the data and gives a new password.
			again, err := s.Create(ctx, a)
			must(t, err)
			db.Close()
			db, err = s.open(t, a, again, Name(a))
			must(t, err)
			if err := db.QueryRow("SELECT COUNT(*) FROM t").Scan(&n); err != nil || n != 42 {
				t.Errorf("after creating it again: %d rows, %v", n, err)
			}

			h, err := s.Health(ctx)
			if s.name == "mysql in the cluster" { // it may look at nothing but its procedures, except for the counters
				err = nil
			}
			must(t, err)
			if h.MaxConnections < 10 || h.Connected < 1 || h.UptimeSeconds < 0 {
				t.Errorf("health %+v", h)
			}

			for range 2 { // with a session open, and again when it's gone
				must(t, s.Drop(ctx, a))
			}
			if x, err := s.open(t, a, again, Name(a)); err == nil {
				x.Close()
				t.Error("the dropped app can sign in")
			}
			x, err := s.open(t, b, other, Name(b))
			must(t, err)
			x.Close()
		})
	}
}

func TestConnectionLimit(t *testing.T) {
	for _, s := range targets(t) {
		if s.name == "mysql in the cluster" { // its procedure sets a fixed limit
			must(t, s.SetConnections(ctx, 1, 1))
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			id := newApp(t, s)
			password, err := s.Create(ctx, id)
			must(t, err)
			must(t, s.SetConnections(ctx, id, 2))
			for i := range 3 {
				db, err := s.open(t, id, password, Name(id))
				defer db.Close()
				if (err == nil) != (i < 2) {
					t.Errorf("connection %d: %v", i+1, err)
				}
			}
		})
	}
}

// PostgreSQL has a second step for an app that writes in spite of the first.
func TestLocked(t *testing.T) {
	for _, s := range targets(t) {
		if s.name != "postgresql" {
			continue
		}
		id := newApp(t, s)
		password, err := s.Create(ctx, id)
		must(t, err)
		for _, locked := range []bool{false, true, false} {
			_, err := s.Freeze(ctx, id, password, locked)
			must(t, err)
			db, err := s.open(t, id, password, Name(id))
			db.Close()
			if (err != nil) != locked {
				t.Errorf("locked %v: %v", locked, err)
			}
		}
		_, err = s.Freeze(ctx, id, password, true)
		must(t, err)
		must(t, s.Unfreeze(ctx, id))
		db, err := s.open(t, id, password, Name(id))
		must(t, err)
		defer db.Close()
		var statement, idle, path string
		must(t, db.QueryRow("SELECT current_setting('statement_timeout'), current_setting('idle_in_transaction_session_timeout'), current_setting('search_path')").Scan(&statement, &idle, &path))
		if statement != "1min" || idle != "61s" || path != "public" {
			t.Errorf("settings %s, %s, %s", statement, idle, path)
		}
		if x, err := s.open(t, id, password, "postgres"); err == nil {
			x.Close()
			t.Error("an app got into the administrator's database")
		}
	}
}

// Every way to fail says what failed and never the password.
func TestFailures(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	l.Close() // nothing answers there now
	port := int64(l.Addr().(*net.TCPAddr).Port)
	password := NewPassword()
	for _, engine := range []string{"mysql", "pg"} {
		a := Options{}.For(Server{Engine: engine, Host: "127.0.0.1", Port: port, User: "u", Password: password})
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		for what, f := range map[string]func() error{
			"create": func() error { _, err := a.Create(c, 1); return err }, "drop": func() error { return a.Drop(c, 1) }, "password": func() error { return a.SetPassword(c, 1, password) },
			"connections": func() error { return a.SetConnections(c, 1, 1) }, "size": func() error { _, err := a.Size(c, 1); return err },
			"freeze": func() error { _, err := a.Freeze(c, 1, password, false); return err }, "unfreeze": func() error { return a.Unfreeze(c, 1) }, "health": func() error { _, err := a.Health(c); return err },
			"foreign password": func() error { return a.SetPassword(c, 1, "x' OR '1'='1") },
		} {
			if err := f(); err == nil || strings.Contains(err.Error(), password) {
				t.Errorf("%s %s: error %v", engine, what, err)
			}
		}
	}
	if got := failure("x", 1, "abcdefgh", errors.New("near 'abcdefgh'")).Error(); got != "x of app 1: near '***'" {
		t.Errorf("a server's quote: %s", got)
	}
}

func TestCertificates(t *testing.T) {
	pg, dir := os.Getenv("POSTGRES_ADMIN_URL"), t.TempDir()
	wrong := filepath.Join(dir, "wrong.pem")
	must(t, os.WriteFile(wrong, []byte("nothing"), 0o600))
	for _, path := range []string{wrong, dir + "/missing"} {
		if _, err := (Options{MySQLCA: path}).For(Server{}).Health(ctx); err == nil {
			t.Errorf("went on with the CA in %s", path)
		}
	}
	for _, s := range []Server{{Engine: "pg", Host: "127.0.0.1", Port: 1, CA: "nothing"}, {Engine: "pg", Host: "/tmp", Port: 5432}} {
		if _, err := (Options{}).For(s).Health(ctx); err == nil || strings.Contains(err.Error(), "connect") {
			t.Errorf("went on with the CA %q at %s: %v", s.CA, s.Host, err)
		}
	}
	if pg == "" {
		return
	}
	s, _ := server(t, pg)
	s.Engine, s.Flavor, s.CA = "pg", "self-managed", foreignCA
	if _, err := (Options{}).For(s).Health(ctx); err == nil || !strings.Contains(err.Error(), "certificate signed by unknown authority") {
		t.Errorf("a server that another CA signed for: %v", err)
	}
	s.CA = ""
	if _, err := (Options{}).For(s).Health(ctx); err != nil {
		t.Errorf("without a CA: %v", err)
	}
}

func TestSure(t *testing.T) {
	for _, c := range []struct {
		Ended
		want bool
	}{{Ended{Path: "app-user"}, true}, {Ended{Path: "pg"}, true}, {Ended{Path: "admin"}, false}, {Ended{Path: "admin", Listed: 1, Killed: 1}, true},
		{Ended{Path: "pg", Listed: 1, Failed: 1}, false}, {Ended{Path: "pg", ListFailed: true}, false}} {
		if c.Sure() != c.want {
			t.Errorf("%+v is sure: %v", c.Ended, !c.want)
		}
	}
}

// foreignCA signed nothing here.
const foreignCA = `-----BEGIN CERTIFICATE-----
MIIBYDCCAQagAwIBAgIUAiRsgl/+HuDHC92ntyz2TeJvFOkwCgYIKoZIzj0EAwIw
FTETMBEGA1UEAwwKYW5vdGhlci1jYTAgFw0yNjEyMzAxOTIzMDhaGA8yMTI2MTIw
NjE5MjMwOFowFTETMBEGA1UEAwwKYW5vdGhlci1jYTBZMBMGByqGSM49AgEGCCqG
SM49AwEHA0IABMHj681X1RwKereQjtpNRU6GD2VcYGDVxjYrO443CQfS1+hXlujh
izEr8vgyAqR0oMlrCpIYvXKibU900B6muROjMjAwMB0GA1UdDgQWBBQUpQUHyH/R
2gKoOVNRTrlZlyx80zAPBgNVHRMBAf8EBTADAQH/MAoGCCqGSM49BAMCA0gAMEUC
IQDRKrV7k27DJ96qff9C3IVB97UHhqiq/dyPSKLn7Hh5rAIgSWtRVRrvDKB/TshA
qsTxL/tQUKCtkOnUqDV18T+AJ58=
-----END CERTIFICATE-----
`

// A password is the only text from outside that comes near a statement. A bad one is refused before anything is sent.
func TestHostilePasswords(t *testing.T) {
	for _, s := range []Server{{Engine: "mysql", Host: "127.0.0.1", Port: 1}, {Engine: "pg", Host: "127.0.0.1", Port: 1}} {
		a := Options{}.For(s)
		for _, p := range []string{"", "'", "x' SUPERUSER --", "x\\", "x\x00", "a b", "x\n", "%s", "é", "x;DROP DATABASE app_1", "$1", "?"} {
			err := a.SetPassword(ctx, 1, p)
			if err == nil {
				t.Fatalf("%s took %q", s.Engine, p)
			}
			if op := (*net.OpError)(nil); errors.As(err, &op) {
				t.Errorf("%s: %q was refused only by the network", s.Engine, p)
			}
			if p != "" && len(p) > 3 && strings.Contains(err.Error(), p) {
				t.Errorf("%s repeats the password: %v", s.Engine, err)
			}
		}
		if err := a.SetPassword(ctx, 1, NewPassword()); err == nil || !strings.Contains(err.Error(), "connect") {
			t.Errorf("%s: a good password should get as far as the network: %v", s.Engine, err)
		}
	}
}

// TestPing signs in to the real servers, and says why it can't without telling the password.
func TestPing(t *testing.T) {
	for name, env := range map[string]string{"mysql": "TEST_DATABASE_URL", "pg": "POSTGRES_ADMIN_URL"} {
		raw := os.Getenv(env)
		if raw == "" {
			continue
		}
		s, my := server(t, raw)
		if my != (name == "mysql") {
			continue
		}
		s.Engine, s.Flavor = name, "self-managed"
		if err := (Options{}).For(s).Ping(ctx); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		s.User, s.Password = "nobody_here", "not-the-password"
		if err := (Options{}).For(s).Ping(ctx); err == nil || Why(err) != "authentication failed" {
			t.Errorf("%s: %v", name, err)
		}
		if name == "pg" {
			s.CA = foreignCA
			if err := (Options{}).For(s).Ping(ctx); err == nil || !strings.HasPrefix(Why(err), "TLS handshake failed") {
				t.Errorf("a server that another CA signed for: %v", err)
			}
		}
	}
	silent, err := net.Listen("tcp", "127.0.0.1:0") // accepts, and never says a word
	must(t, err)
	defer silent.Close()
	for _, engine := range []string{"mysql", "pg"} {
		for host, want := range map[string]string{"127.0.0.1:1": "connection refused", "nowhere.invalid:1": "host name could not be resolved", silent.Addr().String(): "connection timed out"} {
			h, p, _ := net.SplitHostPort(host)
			port, _ := strconv.ParseInt(p, 10, 64)
			ctx, stop := context.WithTimeout(ctx, 3*time.Second)
			err := (Options{}).For(Server{Engine: engine, Host: h, Port: port, User: "u", Password: "not-the-password"}).Ping(ctx)
			stop()
			if err == nil || Why(err) != want {
				t.Errorf("%s at %s: %q, %v", engine, host, Why(err), err)
			}
		}
	}
}

func TestWhy(t *testing.T) {
	for want, errs := range map[string][]error{
		"authentication failed": {&driver.MySQLError{Number: 1045, Message: "Access denied, using not-the-password"}, &pgconn.PgError{Code: "28P01"}, &pgconn.PgError{Code: "28000"}, Refusal("authentication failed")},
		"TLS handshake failed (check the CA certificate and that the server requires TLS)": {x509.UnknownAuthorityError{}, &tls.CertificateVerificationError{Err: errors.New("x")}, tls.RecordHeaderError{}, driver.ErrNoTLS},
		"connection timed out": {context.DeadlineExceeded, os.ErrDeadlineExceeded}, "connection failed": {errors.New("not-the-password"), &driver.MySQLError{Number: 1049}},
	} {
		for _, err := range errs {
			if got := Why(fmt.Errorf("connecting: %w", err)); got != want {
				t.Errorf("%v is %q, want %q", err, got, want)
			}
		}
	}
}
