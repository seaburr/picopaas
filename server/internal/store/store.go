// Package store is the control-plane database: the existing schema, read and written in place. This server never creates
// or alters a table; alembic owns the schema until the Go release is signed off (spec section 1).
package store

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"

	"github.com/seaburr/picopaas/server/internal/config"
)

// DB is the database handle. SQLite (dev and tests) gets one connection: read rows to the end before the next query.
type DB struct {
	*sql.DB
	Dialect Dialect
}

// Open connects using the same DATABASE_URL the Python server takes: mysql+pymysql://, postgresql+psycopg:// (both take
// ?ssl_ca=file) or sqlite:///.
func Open(ctx context.Context, c *config.Config) (*DB, error) {
	db, err := Dial(c)
	if err != nil {
		return nil, err
	}
	return check(ctx, db)
}

// Dial is Open without a look at the database.
func Dial(c *config.Config) (*DB, error) {
	raw := c.DatabaseURL
	if path, ok := strings.CutPrefix(raw, "sqlite:///"); ok {
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("SQLite database: %w (create it with the Python server or alembic first)", err)
		}
		db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?_pragma=busy_timeout(5000)")
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		return &DB{db, SQLite}, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errBadURL
	}
	var db *DB
	switch scheme, _, _ := strings.Cut(u.Scheme, "+"); scheme {
	case "mysql":
		db, err = openMySQL(u)
	case "postgresql", "postgres":
		db, err = openPostgres(u)
	default:
		err = errBadURL
	}
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(c.DBPoolSize + c.DBMaxOverflow)
	db.SetMaxIdleConns(c.DBPoolSize)
	db.SetConnMaxLifetime(time.Duration(c.DBPoolRecycle) * time.Second)
	return db, nil
}

// The URL is never echoed: it holds a password.
var errBadURL = errors.New("DATABASE_URL must be sqlite:///, mysql+pymysql:// or postgresql+psycopg://")

// trust reads the CA file of ?ssl_ca=, or returns nil when there is none.
func trust(u *url.URL) (*tls.Config, error) {
	ca := u.Query().Get("ssl_ca")
	if ca == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(ca)
	if err != nil {
		return nil, fmt.Errorf("ssl_ca: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("ssl_ca holds no certificate")
	}
	return &tls.Config{RootCAs: pool, ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}, nil
}

func openMySQL(u *url.URL) (*DB, error) {
	var err error
	mc := mysql.NewConfig()
	mc.User = u.User.Username()
	mc.Passwd, _ = u.User.Password()
	mc.Net, mc.Addr, mc.DBName = "tcp", u.Host, strings.TrimPrefix(u.Path, "/")
	if u.Port() == "" {
		mc.Addr += ":3306"
	}
	mc.ParseTime, mc.Loc = true, time.UTC
	mc.Timeout = 10 * time.Second
	if mc.TLS, err = trust(u); err != nil {
		return nil, err
	}
	conn, err := mysql.NewConnector(mc)
	if err != nil {
		return nil, err
	}
	return &DB{sql.OpenDB(conn), MySQL}, nil
}

func check(ctx context.Context, db *DB) (*DB, error) {
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&n); err != nil {
		db.Close()
		return nil, fmt.Errorf("the database has no PicoPaaS schema (run the migrations first): %w", err)
	}
	return db, nil
}

// IsIntegrity reports a constraint violation (SQLAlchemy's IntegrityError).
func IsIntegrity(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1048, 1062, 1216, 1217, 1451, 1452:
			return true
		}
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return strings.HasPrefix(pe.Code, "23") // integrity constraint violation
	}
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == 19 // SQLITE_CONSTRAINT and its extended codes
}

// Tx runs fn in a transaction. Inside fn use only tx. K174: a FOR UPDATE that guards a cap must be fn's first statement.
func (db *DB) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // a no-op after Commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// User is a row of users, without the suspension bookkeeping no ported route reads.
type User struct {
	ID                  int64
	Email, PasswordHash string
	Role                string
	AppLimit            int
	Status              string
	CreatedAt           Time
	MustChangePassword  bool
	Timezone            sql.NullString
	Theme               string
	OnboardingDismissed bool
}

// Admin reports the platform_admin role (status is checked separately).
func (u *User) Admin() bool { return u.Role == "platform_admin" }

const userCols = "id, email, password_hash, role, app_limit, status, created_at, must_change_password, timezone, theme, onboarding_dismissed"

func (u *User) fields() []any {
	return []any{&u.ID, &u.Email, &u.PasswordHash, &u.Role, &u.AppLimit, &u.Status, &u.CreatedAt, &u.MustChangePassword, &u.Timezone,
		&u.Theme, &u.OnboardingDismissed}
}

func (db *DB) user(ctx context.Context, where string, arg any) (*User, error) {
	u := &User{}
	err := db.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE "+where, arg).Scan(u.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// ActiveAdmins lists the platform admins who can log in, oldest first.
func (db *DB) ActiveAdmins(ctx context.Context) ([]*User, error) {
	rows, err := db.QueryContext(ctx, "SELECT "+userCols+" FROM users WHERE role = 'platform_admin' AND status = 'active' ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u := &User{}
		if err := rows.Scan(u.fields()...); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// UserByID and UserByEmail return nil, nil when there is no such row.
func (db *DB) UserByID(ctx context.Context, id int64) (*User, error) {
	return db.user(ctx, "id = ?", id)
}
func (db *DB) UserByEmail(ctx context.Context, email string) (*User, error) {
	return db.user(ctx, "email = ?", email)
}

// CreateUser inserts the account, its personal project and its owner membership in one transaction. With first set it
// also claims the platform_init row, whose fixed primary key lets only one signup ever become the platform admin.
func (db *DB) CreateUser(ctx context.Context, email, hash string, first bool, appLimit int) (int64, error) {
	role, status := "user", "pending"
	if first {
		role, status = "platform_admin", "active"
	}
	now := Now()
	var id int64
	err := db.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		if first {
			if _, err = tx.ExecContext(ctx, "INSERT INTO platform_init (id) VALUES (1)"); err != nil {
				return err
			}
		}
		if id, err = db.Insert(ctx, tx, "INSERT INTO users (email, password_hash, role, app_limit, status, created_at, terms_accepted_at, "+
			"must_change_password, theme, onboarding_dismissed) VALUES (?, ?, ?, ?, ?, ?, ?, FALSE, 'dark', FALSE)",
			email, hash, role, appLimit, status, now, now); err != nil {
			return err
		}
		_, err = db.insertProject(ctx, tx, "Personal", fmt.Sprintf("personal-%d", id), true, id)
		return err
	})
	return id, err
}

// APIKey is a row of api_keys, without the key itself: only its hash is stored.
type APIKey struct {
	ID, UserID                                 int64
	Prefix                                     string
	Name, DisabledReason                       sql.NullString
	Scope                                      string
	CreatedAt, LastUsedAt, RevokedAt, Disabled Time
}

const keyCols = "id, user_id, prefix, name, scope, created_at, last_used_at, revoked_at, disabled_at, disabled_reason"

func scanKey(row interface{ Scan(...any) error }) (*APIKey, error) {
	k := &APIKey{}
	err := row.Scan(&k.ID, &k.UserID, &k.Prefix, &k.Name, &k.Scope, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt, &k.Disabled, &k.DisabledReason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return k, nil
}

// LiveKeyByHash finds a key that isn't revoked (it may be disabled); nil when there is none.
func (db *DB) LiveKeyByHash(ctx context.Context, hash string) (*APIKey, error) {
	return scanKey(db.QueryRowContext(ctx, "SELECT "+keyCols+" FROM api_keys WHERE hashed = ? AND revoked_at IS NULL", hash))
}

// OwnedKey finds a key by id among one user's keys; nil when there is none.
func (db *DB) OwnedKey(ctx context.Context, id, userID int64) (*APIKey, error) {
	return scanKey(db.QueryRowContext(ctx, "SELECT "+keyCols+" FROM api_keys WHERE id = ? AND user_id = ?", id, userID))
}

// Keys lists a user's keys, newest first.
func (db *DB) Keys(ctx context.Context, userID int64) ([]*APIKey, error) {
	rows, err := db.QueryContext(ctx, "SELECT "+keyCols+" FROM api_keys WHERE user_id = ? ORDER BY created_at DESC", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*APIKey
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// ActiveKeys counts a user's keys that aren't revoked.
func (db *DB) ActiveKeys(ctx context.Context, userID int64) (n int, err error) {
	err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM api_keys WHERE user_id = ? AND revoked_at IS NULL", userID).Scan(&n)
	return n, err
}

// CreateKey stores a new key's hash and returns the stored row.
func (db *DB) CreateKey(ctx context.Context, userID int64, hash, prefix string, name sql.NullString, scope string) (*APIKey, error) {
	id, err := db.Insert(ctx, db, "INSERT INTO api_keys (user_id, hashed, prefix, name, scope, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		userID, hash, prefix, name, scope, Now())
	if err != nil {
		return nil, err
	}
	k, err := db.OwnedKey(ctx, id, userID)
	if err == nil && k == nil {
		err = errors.New("the new API key is not in the database")
	}
	return k, err
}

// EnginesWithCapacity lists the engines ('mysql', 'pg', in that order) with an active server that has a free slot.
func (db *DB) EnginesWithCapacity(ctx context.Context) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT s.engine FROM db_servers s WHERE s.status = 'active' AND s.max_databases > "+
		"(SELECT COUNT(*) FROM app_databases d WHERE d.db_server_id = s.id)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	free := map[string]bool{}
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return nil, err
		}
		free[e] = true
	}
	out := []string{}
	for _, e := range []string{"mysql", "pg"} {
		if free[e] {
			out = append(out, e)
		}
	}
	return out, rows.Err()
}

// HostSuspended reports whether label is the hostname or platform subdomain of a live app that is suspended.
func (db *DB) HostSuspended(ctx context.Context, label string) (bool, error) {
	var status string
	err := db.QueryRowContext(ctx, "SELECT status FROM apps WHERE (hostname = ? OR platform_subdomain = ?) AND deleted_at IS NULL LIMIT 1",
		label, label).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return status == "suspended", err
}

// Audit writes one audit row. A failure is logged and never reaches the request. Never put a secret in detail.
func (db *DB) Audit(ctx context.Context, actor *User, actorEmail, action string, targetType, targetID any, detail string) {
	var id, target, det any
	if actor != nil {
		id, actorEmail = actor.ID, actor.Email
	}
	if targetID != nil {
		target = fmt.Sprint(targetID)
	}
	if detail != "" {
		det = Cut(detail, 255)
	}
	_, err := db.ExecContext(ctx, "INSERT INTO audit_log (at, actor_id, actor_email, action, target_type, target_id, detail) VALUES (?, ?, ?, ?, ?, ?, ?)",
		Now(), id, sql.NullString{String: actorEmail, Valid: actorEmail != ""}, action, targetType, target, det)
	if err != nil {
		slog.Error("audit log write failed", "action", action, "err", err)
	}
}

// Cut returns the first n characters of s.
func Cut(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}
