// Package manage has the commands for when nobody can sign in as an administrator any more. They run inside the API's pod:
//
//	kubectl exec -it deploy/picopaas-api -- /api manage list-admins
//
// Port of app/manage.py.
package manage

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

// actor is who the audit log names.
const actor = "manage-cli"

// Usage lists the commands.
const Usage = `usage: api manage <command>

  grant-admin <email>     make an existing user a platform admin and activate them
  list-admins             list platform admins (id, email, status)
  reset-password <email>  set and print a temporary password (the user must change it at the next login)

Every change is written to the audit log as "manage-cli".
`

// ErrUsage is for a command that doesn't exist or lacks its email.
var ErrUsage = errors.New("wrong command")

// Run does one command and writes what it has to say to out.
func Run(ctx context.Context, db *store.DB, args []string, out io.Writer) error {
	switch {
	case len(args) == 1 && args[0] == "list-admins":
		return list(ctx, db, out)
	case len(args) == 2 && args[0] == "grant-admin":
		return grant(ctx, db, args[1], out)
	case len(args) == 2 && args[0] == "reset-password":
		return reset(ctx, db, args[1], out)
	}
	return ErrUsage
}

func find(ctx context.Context, db *store.DB, email string) (*store.User, error) {
	u, err := db.UserByEmail(ctx, strings.ToLower(strings.TrimSpace(email)))
	if err == nil && (u == nil || u.Status == "deleted" || u.Status == "rejected") {
		err = errors.New("No such user: " + email)
	}
	return u, err
}

func grant(ctx context.Context, db *store.DB, email string, out io.Writer) error {
	u, err := find(ctx, db, email)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "UPDATE users SET `role` = 'platform_admin', status = 'active' WHERE id = ?", u.ID); err != nil {
		return err
	}
	db.Audit(ctx, nil, actor, "user.promote", "user", u.ID, "was role="+u.Role+" status="+u.Status)
	_, err = fmt.Fprintf(out, "%s is now an active platform admin.\n", u.Email)
	return err
}

func list(ctx context.Context, db *store.DB, out io.Writer) error {
	all, err := store.List(ctx, db, func(u *store.User) []any { return []any{&u.ID, &u.Email, &u.Status} }, "SELECT id, email, status FROM users WHERE `role` = 'platform_admin' ORDER BY id")
	if err != nil {
		return err
	}
	text := "id\temail\tstatus\n"
	for _, u := range all {
		text += fmt.Sprintf("%d\t%s\t%s\n", u.ID, u.Email, u.Status)
	}
	_, err = io.WriteString(out, text)
	return err
}

func reset(ctx context.Context, db *store.DB, email string, out io.Writer) error {
	u, err := find(ctx, db, email)
	if err != nil {
		return err
	}
	raw := make([]byte, 12)
	_, _ = rand.Read(raw) // never fails
	temp := base64.RawURLEncoding.EncodeToString(raw)
	hash, err := security.HashPassword(temp)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "UPDATE users SET password_hash = ?, must_change_password = TRUE WHERE id = ?", hash, u.ID); err != nil {
		return err
	}
	db.Audit(ctx, nil, actor, "user.reset_password", "user", u.ID, "")
	_, err = fmt.Fprintf(out, "Temporary password for %s (shown once; they must change it at login):\n%s\n", u.Email, temp)
	return err
}
