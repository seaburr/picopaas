package manage

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

func TestCommands(t *testing.T) {
	cfg, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.DatabaseURL = storetest.New(t)
	db, err := store.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i, u := range [][3]string{{"admin@example.com", "platform_admin", "suspended"}, {"two@example.com", "user", "pending"}, {"gone@example.com", "user", "rejected"}} {
		if _, err := db.RawForTests().Exec("INSERT INTO users (id, email, password_hash, `role`, status, app_limit, created_at) VALUES (?, ?, 'x', ?, ?, 5, '2026-01-01 00:00:00')", i+1, u[0], u[1], u[2]); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		var out strings.Builder
		err := Run(t.Context(), db, args, &out)
		return out.String(), err
	}
	for _, args := range [][]string{nil, {"x"}, {"grant-admin"}, {"list-admins", "x"}, {"reset-password"}} {
		if out, err := run(args...); !errors.Is(err, ErrUsage) || out != "" {
			t.Error(args, out, err)
		}
	}
	for _, email := range []string{"nobody@example.com", "gone@example.com", "", "' OR 1=1 --"} {
		for _, c := range []string{"grant-admin", "reset-password"} {
			if out, err := run(c, email); err == nil || err.Error() != "No such user: "+email || out != "" {
				t.Error(c, email, out, err)
			}
		}
	}
	if out, err := run("list-admins"); err != nil || out != "id\temail\tstatus\n1\tadmin@example.com\tsuspended\n" {
		t.Error(out, err)
	}
	if out, err := run("grant-admin", " Two@Example.com "); err != nil || out != "two@example.com is now an active platform admin.\n" {
		t.Error(out, err)
	}
	out, err := run("reset-password", "two@example.com")
	lines := strings.Split(out, "\n")
	if err != nil || len(lines) != 3 || len(lines[1]) != 16 {
		t.Fatal(out, err)
	}
	u, err := db.UserByID(t.Context(), 2)
	if err != nil || !u.MustChangePassword || !u.Admin() || u.Status != "active" || !security.VerifyPassword(lines[1], u.PasswordHash) {
		t.Errorf("%+v %v", u, err)
	}
	var log []string
	rows, err := db.RawForTests().Query("SELECT action, target_type, target_id, actor_email, COALESCE(detail, '') FROM audit_log ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var f [5]string
		if err := rows.Scan(&f[0], &f[1], &f[2], &f[3], &f[4]); err != nil {
			t.Fatal(err)
		}
		log = append(log, strings.Join(f[:], "|"))
	}
	if got := strings.Join(log, "\n"); got != "user.promote|user|2|manage-cli|was role=user status=pending\nuser.reset_password|user|2|manage-cli|" || strings.Contains(got, lines[1]) {
		t.Error(got)
	}
	db.Close()
	for _, args := range [][]string{{"list-admins"}, {"grant-admin", "two@example.com"}, {"reset-password", "two@example.com"}} {
		if out, err := run(args...); err == nil || out != "" {
			t.Error(args, out, err)
		}
	}
}
