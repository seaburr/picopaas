package httpapi

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Accounts, as administrators manage them. Port of the user routes in app/routers/admin.py.

const (
	reasonMax  = 500
	noUser     = "We can't find that user. They may have been deleted. Refresh the list."
	noProject  = "We can't find that project."
	noUserKey  = "We can't find that API key for this user. It may already be gone."
	wasTurned  = "This signup was rejected. Approve it first if you want to give them access."
	lastAdmin  = "This is the last active administrator. Promote another user first."
	overLimit  = "That's above the platform's per-account app limit."
	giveReason = "Give a reason."
)

// onUser parses the path's user id and finds the account, for the actions without a body.
func onUser(fn func(*Server, *request, *store.User) (*response, error)) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		id, err := r.id("user_id")
		if err != nil {
			return nil, err
		}
		u, err := s.findUser(r.Context(), id)
		if err != nil {
			return nil, err
		}
		return fn(s, r, u)
	}
}

func (s *Server) findUser(ctx context.Context, id int64) (*store.User, error) {
	u, err := s.db.UserByID(ctx, id)
	if err == nil && (u == nil || u.Status == "deleted") {
		return nil, fail(404, noUser)
	}
	return u, err
}

// ownAppCounts counts live apps per account: those in the personal project, and old ones without a project.
const ownAppCounts = "SELECT CASE WHEN a.project_id IS NULL THEN a.owner_id ELSE p.created_by END AS uid, COUNT(*) FROM apps a " +
	"LEFT JOIN projects p ON p.id = a.project_id WHERE a.deleted_at IS NULL AND (a.project_id IS NULL OR p.is_personal = TRUE) " +
	"AND CASE WHEN a.project_id IS NULL THEN a.owner_id ELSE p.created_by END IN (%) GROUP BY uid"

func (s *Server) usersOut(ctx context.Context, us ...*store.User) ([]pyjson.Obj, error) {
	ids := make([]int64, len(us))
	for i, u := range us {
		ids[i] = u.ID
	}
	apps, err := store.CountBy(ctx, s.db, ownAppCounts, ids)
	if err != nil {
		return nil, err
	}
	keys, err := store.CountBy(ctx, s.db, "SELECT user_id, COUNT(*) FROM api_keys WHERE revoked_at IS NULL AND user_id IN (%) GROUP BY user_id", ids)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(us))
	for i, u := range us {
		out[i] = pyjson.Obj{{K: "id", V: u.ID}, {K: "email", V: u.Email}, {K: "role", V: u.Role}, {K: "app_limit", V: u.AppLimit},
			{K: "app_limit_effective", V: s.appLimit(ctx, u)}, {K: "app_count", V: apps[u.ID]}, {K: "api_key_count", V: keys[u.ID]},
			{K: "status", V: u.Status}, {K: "created_at", V: u.CreatedAt.JSON()}, {K: "terms_accepted_at", V: u.TermsAcceptedAt.JSON()},
			{K: "suspended_reason", V: null(u.SuspendedReason)}, {K: "suspended_at", V: u.SuspendedAt.JSON()}}
	}
	return out, nil
}

// changedUser audits a change and answers with the account as it now is.
func (s *Server) changedUser(r *request, id int64, action, detail string) (*response, error) {
	ctx := r.Context()
	s.db.Audit(ctx, r.user, "", action, "user", id, detail)
	u, err := s.db.UserByID(ctx, id)
	if err != nil || u == nil {
		return nil, fmt.Errorf("user %d after %s: %w", id, action, err)
	}
	out, err := s.usersOut(ctx, u)
	if err != nil {
		return nil, err
	}
	return &response{status: 200, value: out[0]}, nil
}

func (s *Server) listUsers(r *request) (*response, error) {
	us, err := s.db.Users(r.Context(), "status != 'deleted'")
	if err != nil {
		return nil, err
	}
	out, err := s.usersOut(r.Context(), us...)
	return &response{status: 200, value: out}, err
}

func (s *Server) patchUser(r *request) (*response, error) {
	id, e1 := r.id("user_id")
	var limit int64
	m, e2 := pyval.Body(r.body, r.sent)
	if e2 == nil {
		limit, _ = m.Int("app_limit", true, false, 0, 0)
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	u, err := s.findUser(ctx, id)
	if err != nil {
		return nil, err
	}
	ceiling := "max_apps_per_user"
	if u.Admin() {
		ceiling = "max_apps_per_admin"
	}
	if limit > int64(s.set.Int(ctx, ceiling)) {
		return nil, fail(422, overLimit)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE users SET app_limit = ? WHERE id = ?", limit, id); err != nil {
		return nil, err
	}
	return s.changedUser(r, id, "user.update", fmt.Sprintf("app_limit=%d", limit))
}

func (s *Server) approveUser(r *request, u *store.User) (*response, error) {
	switch u.Status {
	case "pending", "rejected":
	case "active":
		return nil, fail(409, "This user was already approved. Refresh the list.")
	default:
		return nil, fail(409, "This user isn't waiting for approval (their status is "+u.Status+"). Refresh the list.")
	}
	ctx, detail := r.Context(), ""
	var personal *store.Project
	if u.Status == "rejected" {
		detail = "from=rejected"
		var err error
		if personal, err = s.db.Personal(ctx, u.ID); err != nil {
			return nil, err
		}
	}
	if err := s.db.Tx(ctx, func(tx *store.Tx) error {
		if personal != nil { // make sure it's there and theirs; revoked API keys stay revoked
			if _, err := tx.ExecContext(ctx, "UPDATE projects SET deleted_at = NULL WHERE id = ?", personal.ID); err != nil {
				return err
			}
			n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM project_members WHERE project_id = ? AND user_id = ?", personal.ID, u.ID)
			if err != nil {
				return err
			}
			if n == 0 {
				if err := store.AddMember(ctx, tx, personal.ID, u.ID, "owner"); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, "UPDATE users SET status = 'active' WHERE id = ?", u.ID)
		return err
	}); err != nil {
		return nil, err
	}
	return s.changedUser(r, u.ID, "user.approve", detail)
}

func (s *Server) promoteUser(r *request, u *store.User) (*response, error) {
	if u.Status != "active" {
		return nil, fail(409, "Only active users can be promoted (this user is "+u.Status+").")
	}
	if u.Admin() {
		return nil, fail(409, "This user is already an administrator. Refresh the list.")
	}
	if _, err := s.db.ExecContext(r.Context(), "UPDATE users SET role = 'platform_admin' WHERE id = ?", u.ID); err != nil {
		return nil, err
	}
	return s.changedUser(r, u.ID, "user.promote", "")
}

func (s *Server) demoteUser(r *request, u *store.User) (*response, error) {
	if !u.Admin() {
		return nil, fail(409, "This user isn't an administrator. Refresh the list.")
	}
	ctx := r.Context()
	if err := s.db.Tx(ctx, func(tx *store.Tx) error {
		// The locked read is the count, so two admins demoting each other at once can't both pass (K174).
		admins, err := store.List(ctx, tx, func(id *int64) []any { return []any{id} },
			"SELECT id FROM users WHERE role = 'platform_admin' AND status = 'active' ORDER BY id"+s.db.ForUpdate())
		if err != nil {
			return err
		}
		if u.Status == "active" && len(admins) <= 1 {
			return fail(409, lastAdmin)
		}
		_, err = tx.ExecContext(ctx, "UPDATE users SET role = 'user' WHERE id = ?", u.ID)
		return err
	}); err != nil {
		return nil, err
	}
	return s.changedUser(r, u.ID, "user.demote", "")
}

func (s *Server) resetPassword(r *request, u *store.User) (*response, error) {
	temp := randomToken(12)
	hash, err := security.HashPassword(temp)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if _, err := s.db.ExecContext(ctx, "UPDATE users SET password_hash = ?, must_change_password = TRUE WHERE id = ?", hash, u.ID); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "user.reset_password", "user", u.ID, "")
	if u.ID == r.user.ID { // the user's sessions have ended, but this administrator has yet to read the new password
		if err := s.startSession(r, u.ID, hash); err != nil {
			return nil, err
		}
	}
	return &response{status: 200, value: pyjson.Obj{{K: "temporary_password", V: temp}}}, nil
}

// --- leaving the platform ---

func (s *Server) deleteUser(r *request, u *store.User) (*response, error) {
	if err := s.protectAdmin(r.Context(), u); err != nil {
		return nil, err
	}
	return s.retire(r, u, "deleted", "user.delete")
}

// rejectUser turns down a signup. The address stays taken, and approving the account later unlocks it.
func (s *Server) rejectUser(r *request, u *store.User) (*response, error) {
	if err := s.protectAdmin(r.Context(), u); err != nil {
		return nil, err
	}
	if u.Status != "pending" {
		return nil, fail(409, "Only a user waiting for approval can be rejected (their status is "+u.Status+"). Refresh the list.")
	}
	return s.retire(r, u, "rejected", "user.reject")
}

// retire ends the account's memberships, apps and keys. Refused while they are the only owner of a project with apps.
func (s *Server) retire(r *request, u *store.User, status, action string) (*response, error) {
	const shared = "JOIN project_members m ON m.project_id = p.id WHERE m.user_id = ? AND p.is_personal = FALSE AND p.deleted_at IS NULL"
	ctx := r.Context()
	ps, err := store.Projects(ctx, s.db, shared, u.ID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(ps))
	for i, p := range ps {
		ids[i] = p.ID
	}
	if err := s.db.LockProjects(ctx, ids, func(tx *store.Tx) error {
		ms, err := store.Memberships(ctx, tx, u.ID) // again, under the lock
		if err != nil {
			return err
		}
		var ownerless []int64
		for _, m := range ms {
			if m.Personal || m.Role != "owner" {
				continue
			}
			others, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM project_members WHERE project_id = ? AND role = 'owner' AND user_id != ?", m.ID, u.ID)
			if err != nil {
				return err
			}
			if others > 0 {
				continue
			}
			apps, err := store.Count(ctx, tx, liveApps, m.ID)
			if err != nil {
				return err
			}
			if apps > 0 {
				return fail(409, fmt.Sprintf("This user is the only owner of the project %s (id %d) and it still has apps. "+
					"Make another member an owner or move the apps first.", m.Name, m.ID))
			}
			ownerless = append(ownerless, m.ID)
		}
		now := store.Now()
		for _, m := range ms {
			if m.Personal {
				continue
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM project_members WHERE project_id = ? AND user_id = ?", m.ID, u.ID); err != nil {
				return err
			}
		}
		for _, id := range ownerless {
			if _, err := tx.ExecContext(ctx, "UPDATE projects SET deleted_at = ? WHERE id = ?", now, id); err != nil {
				return err
			}
		}
		// the reconciler tears these apps down
		if _, err := tx.ExecContext(ctx, "UPDATE apps SET deleted_at = ? WHERE "+store.OwnApps, append([]any{now}, store.OwnArgs(u.ID)...)...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE api_keys SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL", now, u.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE users SET status = ? WHERE id = ?", status, u.ID)
		return err
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", action, "user", u.ID, "")
	return r.noContent()
}

// protectAdmin refuses to stop or remove an administrator: demote them first.
func (s *Server) protectAdmin(ctx context.Context, u *store.User) error {
	if !u.Admin() {
		return nil
	}
	if u.Status == "active" {
		admins, err := s.db.ActiveAdmins(ctx)
		if err != nil {
			return err
		}
		if len(admins) <= 1 {
			return fail(409, lastAdmin)
		}
	}
	return fail(400, "The main administrator account can't be suspended or deleted.")
}

// --- stopping things ---

// via names how the admin authenticated, for the audit trail. The key's id is what the hourly cap counts by (K188).
func (r *request) via() string {
	if r.viaKey {
		return fmt.Sprintf("via=api_key key=%d", r.keyID)
	}
	return "via=session"
}

// guardTarget keeps a leaked admin key from locking the administrators out: stopping with a key never reaches the caller or
// another admin. target may be nil.
func (r *request) guardTarget(target *store.User, self bool) error {
	switch {
	case target == nil:
	case self && target.ID == r.user.ID:
		return fail(403, "You can't suspend or disable yourself.")
	case r.viaKey && target.Admin():
		return fail(403, "Stopping an administrator needs a web login, not an API key.")
	}
	return nil
}

func (s *Server) guardUserStop(r *request, u *store.User) error {
	if !r.viaKey { // the web answers with the main-admin protection first
		if err := s.protectAdmin(r.Context(), u); err != nil {
			return err
		}
	}
	if err := r.guardTarget(u, true); err != nil {
		return err
	}
	if u.Status == "rejected" {
		return fail(409, wasTurned)
	}
	return nil
}

// keyStopGate raises an alert for every stop made with an API key and holds each key to an hourly cap (K188). It counts the
// audit log, so simultaneous calls can overshoot by a few. Web logins pass.
func (s *Server) keyStopGate(r *request) error {
	if !r.viaKey {
		return nil
	}
	ctx := r.Context()
	limit, now := s.set.Int(ctx, "admin_key_stop_actions_per_hour"), time.Now()
	done, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM audit_log WHERE action IN ('user.suspend', 'user.suspend_all', 'project.suspend', "+
		"'app.suspend', 'apikey.disable') AND at >= ? AND (detail LIKE ? OR detail = ?)", store.At(now.Add(-time.Hour)), r.via()+" %", r.via())
	if err != nil {
		return err
	}
	blocked := limit <= 0 || done >= limit
	msg := fmt.Sprintf("An admin API key was used to stop things (%d stop action(s) in the last hour).", done+1)
	if blocked {
		msg = fmt.Sprintf("An admin API key tried to stop more than its hourly limit (%d stop actions in the last hour).", done+1)
	}
	if _, err := s.db.RaiseAlert(ctx, store.Alert{Kind: "admin_key_stop", Severity: "high", Key: fmt.Sprintf("admin_key_stop:%d", r.keyID), Message: msg,
		SubjectType: "api_key", SubjectID: fmt.Sprint(r.keyID), First: now, Last: now,
		Evidence: pyjson.Obj{{K: "stop_actions_last_hour", V: done + 1}, {K: "admin_id", V: r.user.ID}, {K: "blocked", V: blocked}}}); err != nil {
		slog.Error("security alert failed", "kind", "admin_key_stop", "err", err) // never blocks the stop itself
	}
	switch {
	case limit <= 0:
		return fail(429, "Stopping with an admin API key is turned off. Use a web login.")
	case blocked:
		return fail(429, fmt.Sprintf("This admin API key has already made %d stop actions in the last hour (the limit is %d). Use a web login, or wait.", done, limit))
	}
	return nil
}

// reason reads {"reason": ...}: one line of plain text, because it goes into the audit log, a banner, an error and the CLI.
func (r *request) reason(required bool) (string, error) {
	if r.body == nil && !required {
		return "", nil
	}
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return "", err
	}
	o := pyval.Str{Required: required, Nullable: !required, Max: reasonMax}
	if required {
		o.Min = 1
	}
	v, ok := m.Str("reason", o)
	v = strings.Join(strings.FieldsFunc(v, pyval.Space), " ")
	switch {
	case !ok:
	case strings.ContainsFunc(v, func(c rune) bool {
		return unicode.In(c, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Co, unicode.Zl, unicode.Zp)
	}):
		m.Refuse("reason", "The reason can only contain plain printable text.")
	case v == "" && required:
		m.Refuse("reason", giveReason)
	}
	return v, m.Done()
}

// stopUser suspends the account, its personal project and its old apps without one, and calls more (if any) in the same
// transaction.
func (s *Server) stopUser(ctx context.Context, u *store.User, by store.Stop, more func(*store.Tx) error) error {
	personal, err := s.db.Personal(ctx, u.ID)
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(tx *store.Tx) error {
		from := any(u.Status)
		if u.Status == "suspended" { // a new reason keeps the status from before the first suspension
			from = null(u.SuspendedFrom)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE users SET status = 'suspended', suspended_from = ?, suspended_reason = ?, suspended_at = ?, "+
			"suspended_by = ? WHERE id = ?", from, by.Reason, store.Now(), by.By, u.ID); err != nil {
			return err
		}
		if personal.Status != "suspended" { // one suspended on its own keeps its reason, and stays after an unsuspend
			if _, err := s.db.SuspendProject(ctx, tx, personal.ID, by, true, nil); err != nil {
				return err
			}
		}
		if _, err := s.db.SuspendApps(ctx, tx, by, "user", store.OwnApps, store.OwnArgs(u.ID)...); err != nil || more == nil {
			return err
		}
		return more(tx)
	})
}

// startUser lifts what stopUser did, and nothing an admin stopped separately. Returns the apps restored and whether the
// personal project came back.
func (s *Server) startUser(ctx context.Context, tx *store.Tx, u *store.User, personal *store.Project) (apps int, lifted bool, err error) {
	status := "active"
	if u.SuspendedFrom.String == "pending" { // a signup suspended before its approval still needs one
		status = "pending"
	}
	if _, err = tx.ExecContext(ctx, "UPDATE users SET status = ?, suspended_reason = NULL, suspended_at = NULL, suspended_by = NULL, "+
		"suspended_from = NULL WHERE id = ?", status, u.ID); err != nil {
		return 0, false, err
	}
	if personal.Status == "suspended" && personal.ByUser {
		if apps, err = store.UnsuspendProject(ctx, tx, personal.ID, "user"); err != nil {
			return 0, false, err
		}
		lifted = true
	}
	n, err := store.RestoreApps(ctx, tx, "user", store.OwnApps, store.OwnArgs(u.ID)...)
	return apps + n, lifted, err
}

func (s *Server) suspendUser(r *request) (*response, error) {
	id, e1 := r.id("user_id")
	reason, e2 := r.reason(true)
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	u, err := s.findUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.guardUserStop(r, u); err != nil {
		return nil, err
	}
	if err := s.keyStopGate(r); err != nil {
		return nil, err
	}
	if err := s.stopUser(ctx, u, store.Stop{By: r.user.ID, Reason: reason}, nil); err != nil {
		return nil, err
	}
	return s.changedUser(r, id, "user.suspend", r.via()+" reason="+reason)
}

func (s *Server) unsuspendUser(r *request, u *store.User) (*response, error) {
	if u.Status != "suspended" {
		return nil, fail(409, "This user isn't suspended. Refresh the list.")
	}
	ctx := r.Context()
	personal, err := s.db.Personal(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	if err := s.db.Tx(ctx, func(tx *store.Tx) error {
		_, _, err := s.startUser(ctx, tx, u, personal)
		return err
	}); err != nil {
		return nil, err
	}
	return s.changedUser(r, u.ID, "user.unsuspend", r.via())
}

// --- the kill switch: suspend everything a user owns ---

type killApp struct {
	id      int64
	name    string
	project sql.NullInt64
}

// suspendAll suspends the user, every project they own (their co-members stop too) and their active API keys. With
// ?dry_run=true it only lists what would stop.
func (s *Server) suspendAll(r *request) (*response, error) {
	id, e1 := r.id("user_id")
	q := pyval.Query(r.URL.RawQuery)
	dry, _ := q.Bool("dry_run", false, false)
	reason, e2 := r.reason(false)
	if err := pyval.Join(e1, q.Done(), e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	u, err := s.findUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.guardUserStop(r, u); err != nil {
		return nil, err
	}
	personal, err := s.db.Personal(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	all, err := store.Projects(ctx, s.db, "WHERE p.id = ? OR (p.deleted_at IS NULL AND p.id IN "+
		"(SELECT project_id FROM project_members WHERE user_id = ? AND role = 'owner')) ORDER BY p.id", personal.ID, u.ID)
	if err != nil {
		return nil, err
	}
	var plan, skipped, stop []*store.Project
	var stopIDs []int64
	for _, p := range all {
		if r.viaKey && p.ID != personal.ID {
			owned, err := s.adminOwned(ctx, p.ID)
			if err != nil {
				return nil, err
			}
			if owned { // a key never stops a project an administrator owns or co-owns
				skipped = append(skipped, p)
				continue
			}
		}
		plan = append(plan, p)
		if p.Status != "suspended" {
			stop, stopIDs = append(stop, p), append(stopIDs, p.ID)
		}
	}
	in, args := store.In(stopIDs)
	apps, err := store.List(ctx, s.db, func(a *killApp) []any { return []any{&a.id, &a.name, &a.project} },
		"SELECT id, name, project_id FROM apps WHERE deleted_at IS NULL AND status != 'suspended' AND (project_id IN "+in+
			" OR (project_id IS NULL AND owner_id = ?)) ORDER BY CASE WHEN project_id IS NULL THEN 1 ELSE 0 END, project_id, id", append(args, u.ID)...)
	if err != nil {
		return nil, err
	}
	keys, err := s.db.KeysWhere(ctx, "user_id = ? AND revoked_at IS NULL AND disabled_at IS NULL ORDER BY id", u.ID)
	if err != nil {
		return nil, err
	}
	runs, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM kaisen_runs r JOIN kaisen_builds b ON b.id = r.build_id "+
		"WHERE r.status IN ('queued', 'running') AND (b.project_id IN "+in+" OR r.started_by = ?)", append(args, u.ID)...)
	if err != nil {
		return nil, err
	}
	planOut, err := s.killProjects(ctx, plan)
	if err != nil {
		return nil, err
	}
	skippedOut, err := s.killProjects(ctx, skipped)
	if err != nil {
		return nil, err
	}
	appsOut, keysOut := make([]pyjson.Obj, len(apps)), make([]pyjson.Obj, len(keys))
	for i, a := range apps {
		appsOut[i] = pyjson.Obj{{K: "id", V: a.id}, {K: "name", V: a.name}, {K: "project_id", V: number(a.project)}}
	}
	for i, k := range keys {
		keysOut[i] = pyjson.Obj{{K: "id", V: k.ID}, {K: "prefix", V: k.Prefix}, {K: "name", V: null(k.Name)}, {K: "scope", V: k.Scope}}
	}
	out := pyjson.Obj{{K: "dry_run", V: dry}, {K: "user_id", V: u.ID}, {K: "email", V: u.Email}, {K: "projects", V: planOut}, {K: "apps", V: appsOut},
		{K: "keys", V: keysOut}, {K: "projects_suspended", V: len(stop)}, {K: "apps_stopped", V: len(apps)}, {K: "keys_disabled", V: len(keys)},
		{K: "kaisen_runs_signalled", V: runs}, {K: "skipped_projects", V: skippedOut}}
	if dry {
		return &response{status: 200, value: out}, nil
	}
	if reason == "" {
		return nil, fail(422, giveReason)
	}
	if err := s.keyStopGate(r); err != nil {
		return nil, err
	}
	by := store.Stop{By: r.user.ID, Reason: reason}
	if err := s.stopUser(ctx, u, by, func(tx *store.Tx) error {
		for _, p := range stop {
			if p.ID == personal.ID { // stopUser did it
				continue
			}
			if _, err := s.db.SuspendProject(ctx, tx, p.ID, by, false, u.ID); err != nil {
				return err
			}
		}
		now := store.Now()
		for _, k := range keys {
			if err := disableKey(ctx, tx, k.ID, by, "user", now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "user.suspend_all", "user", u.ID,
		fmt.Sprintf("%s projects=%d apps=%d keys=%d runs=%d reason=%s", r.via(), len(stop), len(apps), len(keys), runs, reason))
	return &response{status: 200, value: out}, nil
}

func (s *Server) killProjects(ctx context.Context, ps []*store.Project) ([]pyjson.Obj, error) {
	apps, members, err := s.projectCounts(ctx, ps)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(ps))
	for i, p := range ps {
		out[i] = pyjson.Obj{{K: "id", V: p.ID}, {K: "name", V: p.Name}, {K: "is_personal", V: p.Personal}, {K: "app_count", V: apps[p.ID]},
			{K: "member_count", V: members[p.ID]}, {K: "already_suspended", V: p.Status == "suspended"}}
	}
	return out, nil
}

// restoreAll undoes suspendAll. What an admin stopped separately stays stopped.
func (s *Server) restoreAll(r *request, u *store.User) (*response, error) {
	ctx := r.Context()
	ps, err := store.Projects(ctx, s.db, "WHERE p.suspended_kill_user_id = ? AND p.status = 'suspended' AND p.deleted_at IS NULL ORDER BY p.id", u.ID)
	if err != nil {
		return nil, err
	}
	const killed = "user_id = ? AND disabled_via = 'user' AND disabled_at IS NOT NULL AND revoked_at IS NULL"
	keys, err := s.db.KeysWhere(ctx, killed, u.ID)
	if err != nil {
		return nil, err
	}
	if u.Status != "suspended" && len(ps) == 0 && len(keys) == 0 {
		return nil, fail(409, "There's nothing to restore for this user. Refresh the list.")
	}
	personal, err := s.db.Personal(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	apps, projects := 0, len(ps)
	if err := s.db.Tx(ctx, func(tx *store.Tx) error {
		if u.Status == "suspended" {
			n, lifted, err := s.startUser(ctx, tx, u, personal)
			if err != nil {
				return err
			}
			if apps += n; lifted {
				projects++
			}
		}
		for _, p := range ps {
			n, err := store.UnsuspendProject(ctx, tx, p.ID, "project")
			if err != nil {
				return err
			}
			apps += n
		}
		for _, k := range keys {
			if err := enableKey(ctx, tx, k.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "user.restore_all", "user", u.ID, fmt.Sprintf("%s projects=%d apps=%d keys=%d", r.via(), projects, apps, len(keys)))
	return &response{status: 200, value: pyjson.Obj{{K: "user_id", V: u.ID}, {K: "email", V: u.Email}, {K: "projects_restored", V: projects},
		{K: "apps_restored", V: apps}, {K: "keys_enabled", V: len(keys)}}}, nil
}

// --- a user's API keys ---

func (s *Server) listUserKeys(r *request, u *store.User) (*response, error) {
	return s.keysOut(r.Context(), u.ID)
}

// userKey finds one of a user's keys.
func (s *Server) userKey(r *request, userID, keyID int64) (*store.User, *store.APIKey, error) {
	u, err := s.findUser(r.Context(), userID)
	if err != nil {
		return nil, nil, err
	}
	k, err := s.db.OwnedKey(r.Context(), keyID, u.ID)
	if err == nil && k == nil {
		err = fail(404, noUserKey)
	}
	return u, k, err
}

func (s *Server) revokeUserKey(r *request) (*response, error) {
	id, e1 := r.id("user_id")
	keyID, e2 := r.id("key_id")
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	if r.viaKey {
		return nil, fail(403, "API keys can only be revoked from the web UI, not with an API key.")
	}
	u, k, err := s.userKey(r, id, keyID)
	if err != nil {
		return nil, err
	}
	if !k.RevokedAt.Valid {
		ctx := r.Context()
		if _, err := s.db.ExecContext(ctx, "UPDATE api_keys SET revoked_at = ? WHERE id = ?", store.Now(), k.ID); err != nil {
			return nil, err
		}
		s.db.Audit(ctx, r.user, "", "apikey.admin_revoke", "api_key", k.ID, fmt.Sprintf("user_id=%d prefix=%s", u.ID, k.Prefix))
	}
	return r.noContent()
}

func disableKey(ctx context.Context, q store.Q, id int64, by store.Stop, via string, at store.Time) error {
	_, err := q.ExecContext(ctx, "UPDATE api_keys SET disabled_at = ?, disabled_by = ?, disabled_reason = ?, disabled_via = ? WHERE id = ?",
		at, by.By, by.Reason, via, id)
	return err
}

func enableKey(ctx context.Context, q store.Q, id int64) error {
	_, err := q.ExecContext(ctx, "UPDATE api_keys SET disabled_at = NULL, disabled_by = NULL, disabled_reason = NULL, disabled_via = NULL WHERE id = ?", id)
	return err
}

func (s *Server) disableUserKey(r *request) (*response, error) {
	id, e1 := r.id("user_id")
	keyID, e2 := r.id("key_id")
	reason, e3 := r.reason(true)
	if err := pyval.Join(e1, e2, e3); err != nil {
		return nil, err
	}
	ctx := r.Context()
	u, err := s.findUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := r.guardTarget(u, true); err != nil {
		return nil, err
	}
	u, k, err := s.userKey(r, id, keyID)
	switch {
	case err != nil:
		return nil, err
	case k.RevokedAt.Valid:
		return nil, fail(409, "This key was already revoked, so there's nothing to disable. Refresh the list.")
	case k.Disabled.Valid:
		return nil, fail(409, "This key is already disabled. Refresh the list.")
	}
	if err := s.keyStopGate(r); err != nil {
		return nil, err
	}
	if err := disableKey(ctx, s.db, k.ID, store.Stop{By: r.user.ID, Reason: reason}, "admin", store.Now()); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "apikey.disable", "api_key", k.ID, fmt.Sprintf("%s user_id=%d prefix=%s reason=%s", r.via(), u.ID, k.Prefix, reason))
	return s.changedKey(ctx, u.ID, k.ID)
}

func (s *Server) enableUserKey(r *request) (*response, error) {
	id, e1 := r.id("user_id")
	keyID, e2 := r.id("key_id")
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	u, k, err := s.userKey(r, id, keyID)
	if err != nil {
		return nil, err
	}
	if !k.Disabled.Valid {
		return nil, fail(409, "This key isn't disabled. Refresh the list.")
	}
	ctx := r.Context()
	if err := enableKey(ctx, s.db, k.ID); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "apikey.enable", "api_key", k.ID, fmt.Sprintf("%s user_id=%d prefix=%s", r.via(), u.ID, k.Prefix))
	return s.changedKey(ctx, u.ID, k.ID)
}

func (s *Server) changedKey(ctx context.Context, userID, id int64) (*response, error) {
	k, err := s.db.OwnedKey(ctx, id, userID)
	if err != nil || k == nil {
		return nil, fmt.Errorf("API key %d after a change: %w", id, err)
	}
	return &response{status: 200, value: keyOut(k)}, nil
}
