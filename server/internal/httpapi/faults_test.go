package httpapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"

	"modernc.org/sqlite"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// faulty is a SQLite connection that fails one chosen statement.
type faulty struct {
	path string
	left *int // statements until the failure; negative = never
}

var errInjected = errors.New("injected failure: secret-looking detail")

func (f faulty) Driver() driver.Driver { return &sqlite.Driver{} }
func (f faulty) Connect(context.Context) (driver.Conn, error) {
	c, err := (&sqlite.Driver{}).Open(f.path)
	return faultyConn{c, f.left}, err
}

type faultyConn struct {
	driver.Conn
	left *int
}

func (c faultyConn) trip() error {
	*c.left--
	if *c.left == 0 {
		return errInjected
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

// tables that a request may still write to when it fails: throttles count attempts, and the audit log is best effort.
var sideTables = []string{"auth_throttle", "audit_log"}

func snapshot(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range []string{"users", "projects", "project_members", "project_invites", "api_keys", "platform_settings", "platform_init", "auth_throttle", "audit_log"} {
		rows, err := db.Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for i, c := range cols {
				if c != "last_used_at" { // a key's bookkeeping may be saved before the failure
					out[table] += fmt.Sprintf("%v|", vals[i])
				}
			}
			out[table] += "\n"
		}
		rows.Close()
	}
	return out
}

// TestDatabaseFailures makes each statement of each route fail in turn. A failed request must answer a bare 500, leak
// nothing, and leave no half-finished change behind.
func TestDatabaseFailures(t *testing.T) {
	storetest.SQLiteOnly(t)
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	calls := []struct {
		method, path, body, as string
		status                 int
	}{
		{"POST", "/auth/register", `{"email":"new@example.com","password":"not-the-password","accept_terms":true}`, "", 201},
		{"POST", "/auth/register", `{"email":"two@example.com","password":"not-the-password","accept_terms":true}`, "", 201},
		{"POST", "/auth/login", `{"email":"admin@example.com","password":"not-the-password"}`, "", 200},
		{"POST", "/auth/login", `{"email":"admin@example.com","password":"wrong-one"}`, "", 401},
		{"GET", "/auth/me", "", "admin", 200},
		{"GET", "/auth/me", "", "key", 200},
		{"PATCH", "/auth/me", `{"theme":"light"}`, "admin", 200},
		{"POST", "/auth/change-password", `{"current_password":"not-the-password","new_password":"not-the-password-2"}`, "admin", 204},
		{"GET", "/bootstrap", "", "admin", 200},
		{"POST", "/api/keys", `{"name":"ci"}`, "admin", 201},
		{"GET", "/api/keys", "", "admin", 200},
		{"DELETE", "/api/keys/1", "", "admin", 204},
		{"POST", "/projects", `{"name":"New"}`, "admin", 201},
		{"GET", "/projects", "", "admin", 200},
		{"GET", "/projects/3", "", "admin", 200},
		{"PATCH", "/projects/3", `{"name":"Other"}`, "admin", 200},
		{"DELETE", "/projects/3", "", "admin", 204},
		{"GET", "/projects/3/members", "", "admin", 200},
		{"PATCH", "/projects/3/members/2", `{"role":"member"}`, "admin", 200},
		{"PATCH", "/projects/3/members/2", `{"role":"owner"}`, "admin", 200},
		{"DELETE", "/projects/3/members/2", "", "admin", 204},
		{"POST", "/projects/3/leave", "", "two", 204},
		{"POST", "/projects/3/invites", `{"email":"x@example.com"}`, "admin", 201},
		{"GET", "/projects/3/invites", "", "admin", 200},
		{"DELETE", "/projects/3/invites/1", "", "admin", 204},
		{"POST", "/invites/open-invite/accept", "", "three", 200},
		{"GET", "/admin/settings", "", "admin", 200},
		{"PUT", "/admin/settings", `{"settings":{"max_replicas":4,"holiday_snow":false,"max_apps_per_user":50}}`, "admin", 200},
		{"PUT", "/admin/banner", `{"enabled":true,"level":"info","title":"Hi","text":"There"}`, "admin", 200},
		{"POST", "/root/admin-reset", "", "root", 200},
	}
	root := strings.Repeat("root-key-for-tests-", 2)
	for _, call := range calls {
		t.Run(call.method+" "+call.path, func(t *testing.T) {
			t.Parallel()
			for n := 0; ; n++ { // 0 = no failure, to see that the call works at all
				c := start(t, map[string]string{"ROOT_MANAGEMENT_KEY": root})
				as := map[string][]string{"": nil, "root": {"Authorization", "Bearer " + root}}
				for _, u := range []string{"admin", "two", "three"} {
					as[u] = []string{"Cookie", c.signup(u + "@example.com")}
				}
				_, key := c.key(as["admin"][1], "")
				as["key"] = []string{"Authorization", "Bearer " + key}
				c.want(201, c.do("POST", "/projects", `{"name":"Team"}`, as["admin"]...))
				c.exec("UPDATE users SET status = 'active'")
				// ids: personal projects 1, 2, 4 depend on signup order, so pin the team's
				c.exec("UPDATE project_members SET project_id = 99 WHERE project_id = 3")
				c.exec("UPDATE projects SET id = 99 WHERE id = 3")
				c.exec("UPDATE project_members SET project_id = 3 WHERE project_id = 4")
				c.exec("UPDATE projects SET id = 3 WHERE id = 4")
				c.exec("INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (3, 2, ?, ?)",
					map[bool]string{true: "member", false: "owner"}[call.body == `{"role":"owner"}`], store.Now())
				c.exec("INSERT INTO project_invites (project_id, token_hash, role, invited_by, created_at, expires_at) VALUES (3, ?, 'member', 1, ?, '2099-01-01 00:00:00')",
					tokenHash("open-invite"), store.Now())
				before := snapshot(t, c.db.DB)

				left := -1
				if n > 0 {
					left = n
				}
				path := strings.TrimPrefix(c.api.cfg.DatabaseURL, "sqlite:///")
				c.db.Close()
				db := &store.DB{DB: sql.OpenDB(faulty{path, &left}), Dialect: store.SQLite}
				db.SetMaxOpenConns(1)
				api, err := New(c.api.cfg, db, nil)
				if err != nil {
					t.Fatal(err)
				}
				c.api, c.db = api, db
				w := c.do(call.method, call.path, call.body, as[call.as]...)
				reached := n == 0 || left <= 0
				left = -1
				after := snapshot(t, db.DB)
				db.Close()

				if strings.Contains(w.Body.String(), "injected failure") || strings.Contains(w.Body.String(), "SELECT ") {
					t.Fatalf("statement %d: the error leaked: %s", n, w.Body)
				}
				switch {
				case w.Code == call.status: // no failure, or one that is meant to be survivable
				case w.Code == 500 && n > 0:
					if w.Header().Get("X-Content-Type-Options") == "" {
						t.Error("a 500 without the security headers")
					}
					if w.Header().Get("Set-Cookie") != "" {
						t.Errorf("statement %d: a failed request started a session", n)
					}
					for _, side := range sideTables {
						delete(before, side)
						delete(after, side)
					}
					if !maps.Equal(before, after) && !lateFailure(call.method, call.path, before, after) {
						t.Errorf("statement %d: a failed request changed the database", n)
					}
				default:
					t.Errorf("statement %d: status %d: %s", n, w.Code, w.Body)
				}
				if !reached {
					return
				}
			}
		})
	}
}

// lateFailure: these routes commit one complete change and then read it back, so a failure after the commit is a 500 with
// the change in place, as in the Python server. A torn change would touch only part of these tables.
func lateFailure(method, path string, before, after map[string]string) bool {
	whole := map[string][]string{
		"POST /auth/register":              {"project_members", "projects", "users"},
		"PATCH /auth/me":                   {"users"},
		"POST /api/keys":                   {"api_keys"},
		"POST /projects":                   {"project_members", "projects"},
		"PATCH /projects/3":                {"projects"},
		"PATCH /projects/3/members/2":      {"project_members"},
		"POST /projects/3/invites":         {"project_invites"},
		"POST /invites/open-invite/accept": {"project_invites", "project_members"},
		"PUT /admin/settings":              {"platform_settings"},
	}[method+" "+path]
	var changed []string
	for k := range after { // a table that was empty has no entry in before
		if before[k] != after[k] {
			changed = append(changed, k)
		}
	}
	slices.Sort(changed)
	return whole != nil && slices.Equal(changed, whole)
}

func TestStorageProviderWithoutAnObjectStore(t *testing.T) {
	c := start(t, map[string]string{"CLOUD_PROVIDER": "aws"})
	admin := c.signup("admin@example.com")
	c.want(500, c.do("GET", "/auth/me", "", "Cookie", admin))
	if _, err := config.Load(func(k string) string { return map[string]string{"CLOUD_PROVIDER": "nope"}[k] }); err == nil {
		t.Error("an unknown provider was accepted")
	}
}
