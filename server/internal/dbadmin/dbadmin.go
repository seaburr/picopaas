// Package dbadmin manages the databases of apps on the servers an administrator registered: one database and one user for
// each app, both named app_<id>. Port of app/providers/{mysql,postgres,db_flavor}.py.
package dbadmin

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	connectTimeout = 10 * time.Second
	passwordLength = 32
	letters        = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

// Admin manages the apps' databases on one server.
type Admin interface {
	// Create makes an app's database and user and returns the password. What an earlier attempt left behind is reused.
	Create(ctx context.Context, app int64) (password string, err error)
	// Drop removes both. If they are gone already, that's fine.
	Drop(ctx context.Context, app int64) error
	SetPassword(ctx context.Context, app int64, password string) error
	// SetConnections changes how many connections the app may have at once.
	SetConnections(ctx context.Context, app, limit int64) error
	Size(ctx context.Context, app int64) (bytes int64, err error)
	// Freeze stops the app from writing and ends its sessions, because an open one would keep its old rights. locked also
	// keeps it out altogether, where the server can't stop writes. password is the app's own, or "".
	Freeze(ctx context.Context, app int64, password string, locked bool) (*Ended, error)
	Unfreeze(ctx context.Context, app int64) error
	Health(ctx context.Context) (*Health, error)
	// Ping signs in. Why says in words what an error of it means.
	Ping(ctx context.Context) error
}

// Ended says what became of an app's open sessions.
type Ended struct {
	Listed, Killed, Failed int64
	ListFailed             bool
	Path                   string // who ended them: app-user, admin, admin-proc or pg
}

// Sure reports that no session of the app is left. An administrator without the right to see the app's sessions finds none.
func (e *Ended) Sure() bool {
	return e.Failed == 0 && !e.ListFailed && (e.Listed > 0 || e.Path == "app-user" || e.Path == "pg")
}

// Health is how a server is doing.
type Health struct{ Connected, Running, MostConnected, MaxConnections, DataBytes, UptimeSeconds int64 }

// Server says where a server is and how to sign in as its administrator.
type Server struct {
	Engine, Host   string // Engine is mysql or pg
	Port           int64
	User, Password string
	CA             string // PostgreSQL: the certificate that signed the server's, as PEM
	Flavor         string // whose server it is
}

// Options are the platform's settings.
type Options struct {
	Procedures                      bool   // MySQL in the cluster: its administrator may only call the procedures in deploy/mysql
	MySQLCA                         string // a file; MySQL is reached without TLS when it is ""
	MySQLConnections                int
	PGConnections                   int
	PGStatementMillis, PGIdleMillis int
}

// For returns the administrator of a server.
func (o Options) For(s Server) Admin {
	if s.Engine == "pg" {
		return &postgres{s, o}
	}
	return &mysql{s, o}
}

// managed is a database server that DigitalOcean runs.
const managed = "do-managed"

// Flavors are the kinds of servers; the first is the default.
var Flavors = []string{managed, "self-managed", "rds", "cloudsql"}

// Name is the name of an app's database and of its user.
func Name(app int64) string { return fmt.Sprintf("app_%d", app) }

// NewPassword returns a random password of letters and digits.
func NewPassword() string {
	b := make([]byte, passwordLength)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			panic(err) // crypto/rand doesn't fail
		}
		b[i] = letters[n.Int64()]
	}
	return string(b)
}

var plainRE = regexp.MustCompile(`^[A-Za-z0-9]{8,128}$`)

// plain refuses a password that isn't one of ours. The statements that set one take no parameters on some servers.
func plain(password string) error {
	if plainRE.MatchString(password) {
		return nil
	}
	return errors.New("dbadmin: not a generated password")
}

// failure says what failed, without the password: a server quotes parts of a statement it doesn't understand.
func failure(what string, app int64, password string, err error) error {
	if err == nil {
		return nil
	}
	if password != "" && strings.Contains(err.Error(), password) {
		err = errors.New(strings.ReplaceAll(err.Error(), password, "***"))
	}
	return fmt.Errorf("%s of app %d: %w", what, app, err)
}

func roots(pem []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("the database's CA certificate can't be read")
	}
	return pool, nil
}

// trustFile verifies the server's certificate and name against the CA in a file.
func trustFile(path, host string) (*tls.Config, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool, err := roots(pem)
	return &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12}, err
}

// signedBy checks a server's certificate against a CA but not its name: managed servers are also reached by private names
// that aren't in it.
func signedBy(pem string) (func(tls.ConnectionState) error, error) {
	pool, err := roots([]byte(pem))
	if err != nil {
		return nil, err
	}
	return func(s tls.ConnectionState) error {
		o := x509.VerifyOptions{Roots: pool, Intermediates: x509.NewCertPool()}
		for _, c := range s.PeerCertificates[1:] {
			o.Intermediates.AddCert(c)
		}
		_, err := s.PeerCertificates[0].Verify(o)
		return err
	}, nil
}

// Refusal is an error that people may read as it is.
type Refusal string

func (r Refusal) Error() string { return string(r) }

// Why says what kept us from signing in to a server. It never repeats what the server or the driver said, because that can
// have the password in it.
func Why(err error) string {
	if r, ok := errors.AsType[Refusal](err); ok {
		return string(r)
	}
	if e, ok := errors.AsType[*driver.MySQLError](err); ok && e.Number == 1045 {
		return "authentication failed"
	}
	if e, ok := errors.AsType[*pgconn.PgError](err); ok && (e.Code == "28P01" || e.Code == "28000") {
		return "authentication failed"
	}
	_, unverified := errors.AsType[*tls.CertificateVerificationError](err)
	_, unknown := errors.AsType[x509.UnknownAuthorityError](err)
	_, plain := errors.AsType[tls.RecordHeaderError](err)
	_, alert := errors.AsType[tls.AlertError](err)
	_, nowhere := errors.AsType[*net.DNSError](err)
	wait, waited := errors.AsType[net.Error](err)
	text := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded) || waited && wait.Timeout():
		return "connection timed out"
	case unverified || unknown || plain || alert || strings.Contains(text, "tls") || strings.Contains(text, "x509"):
		return "TLS handshake failed (check the CA certificate and that the server requires TLS)"
	case nowhere:
		return "host name could not be resolved"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	}
	return "connection failed"
}
