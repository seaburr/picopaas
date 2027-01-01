package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Projects own apps. Non-members always get a 404, members who aren't owners a 403 on owner-only actions. Port of
// app/projects.py and app/routers/projects.py.

// id parses an int path parameter.
func (r *request) id(name string) (int64, error) { return pyval.PathInt(name, r.params[name]) }

// writable refuses a write to a suspended project, owners included. Only owners see the reason.
func (r *request) writable(p *store.Project, owner bool) error {
	if p.Status != "suspended" || safeMethod(r.Method) {
		return nil
	}
	why := ""
	if reason := pyval.Strip(p.Reason.String); owner && reason != "" {
		why = " Reason: " + reason
	}
	return fail(403, "This project is suspended by an administrator, so it is read-only: you can look but not change anything."+
		why+" Contact an administrator to get it restored.")
}

type access struct {
	owner          bool // only an owner may do this
	allowSuspended bool // stays open while the project is suspended (leaving it)
}

func (s *Server) project(r *request, id int64, a access) (*store.Membership, error) {
	m, err := store.MembershipOf(r.Context(), s.db, id, r.user.ID)
	switch {
	case err != nil:
		return nil, err
	case m == nil:
		return nil, fail(404, noProject)
	case a.owner && m.Role != "owner":
		return nil, fail(403, "Only a project owner can do that.")
	case a.allowSuspended:
		return m, nil
	}
	return m, r.writable(&m.Project, m.Role == "owner")
}

func (s *Server) sharedProject(r *request, id int64, a access) (*store.Membership, error) {
	m, err := s.project(r, id, a)
	if err == nil && m.Personal {
		return nil, fail(409, "Your personal project can't be shared, renamed or deleted. Create a new project for a team.")
	}
	return m, err
}

// projectAppLimit is how many active apps a project may have.
func (s *Server) projectAppLimit(ctx context.Context, q store.Q, p *store.Project) (int, error) {
	if p.Personal {
		u := store.User{Role: "user"}
		if err := q.QueryRowContext(ctx, "SELECT role, app_limit FROM users WHERE id = ?", p.CreatedBy).Scan(&u.Role, &u.AppLimit); err != nil {
			return 0, fmt.Errorf("personal project %d has no owner: %w", p.ID, err)
		}
		return s.appLimit(ctx, &u), nil
	}
	base := s.cfg.ProjectAppLimit
	if p.AppLimit.Valid {
		base = int(p.AppLimit.Int64)
	}
	return min(base, s.set.Int(ctx, "max_apps_per_user")), nil
}

const (
	memberCounts = "SELECT project_id, COUNT(*) FROM project_members WHERE project_id IN (%) GROUP BY project_id"
	appCounts    = "SELECT project_id, COUNT(*) FROM apps WHERE project_id IN (%) AND deleted_at IS NULL GROUP BY project_id"
	liveApps     = "SELECT COUNT(*) FROM apps WHERE project_id = ? AND deleted_at IS NULL"
)

func (s *Server) projectsOut(ctx context.Context, ms ...*store.Membership) ([]pyjson.Obj, error) {
	ids := make([]int64, len(ms))
	for i, m := range ms {
		ids[i] = m.ID
	}
	members, err := store.CountBy(ctx, s.db, memberCounts, ids)
	if err != nil {
		return nil, err
	}
	apps, err := store.CountBy(ctx, s.db, appCounts, ids)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(ms))
	for i, m := range ms {
		limit, err := s.projectAppLimit(ctx, s.db, &m.Project)
		if err != nil {
			return nil, err
		}
		var own, reason any
		if m.AppLimit.Valid {
			own = m.AppLimit.Int64
		}
		if m.Role == "owner" { // members only see that it is suspended
			reason = null(m.Reason)
		}
		out[i] = pyjson.Obj{{K: "id", V: m.ID}, {K: "name", V: m.Name}, {K: "slug", V: m.Slug}, {K: "is_personal", V: m.Personal}, {K: "role", V: m.Role},
			{K: "member_count", V: members[m.ID]}, {K: "app_count", V: apps[m.ID]}, {K: "app_limit", V: own}, {K: "app_limit_effective", V: limit},
			{K: "created_at", V: m.CreatedAt.JSON()}, {K: "status", V: m.Status}, {K: "suspended_reason", V: reason}, {K: "suspended_at", V: m.SuspendedAt.JSON()}}
	}
	return out, nil
}

// projectOut answers with one project as the caller now sees it.
func (s *Server) projectOut(r *request, status int, id int64) (*response, error) {
	m, err := store.MembershipOf(r.Context(), s.db, id, r.user.ID)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fail(404, "We can't find that project.")
	}
	out, err := s.projectsOut(r.Context(), m)
	if err != nil {
		return nil, err
	}
	return &response{status: status, value: out[0]}, nil
}

func projectName(r *request) (string, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return "", err
	}
	name, ok := m.Str("name", pyval.Str{Required: true, Min: 1, Max: 80})
	if name = pyval.Strip(name); ok && name == "" {
		m.Refuse("name", "Give the project a name.")
	}
	return name, m.Done()
}

// uniqueName consults only the caller's own projects, so other people's names are never revealed.
func uniqueName(ctx context.Context, q store.Q, userID int64, name string, except int64) error {
	n, err := store.Count(ctx, q, "SELECT COUNT(*) FROM projects p JOIN project_members m ON m.project_id = p.id "+
		"WHERE m.user_id = ? AND p.deleted_at IS NULL AND LOWER(TRIM(p.name)) = ? AND p.id != ?", userID, strings.ToLower(name), except)
	if err == nil && n > 0 {
		return fail(409, "You already have a project named "+name+".")
	}
	return err
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

func newSlug(ctx context.Context, q store.Q, name string) (string, error) {
	base := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if base = base[:min(len(base), 60)]; base == "" {
		base = "project"
	}
	for {
		b := make([]byte, 2)
		rand.Read(b)
		slug := base + "-" + hex.EncodeToString(b)
		if n, err := store.Count(ctx, q, "SELECT COUNT(*) FROM projects WHERE slug = ?", slug); err != nil || n == 0 {
			return slug, err
		}
	}
}

func (s *Server) createProject(r *request) (*response, error) {
	name, err := projectName(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	var id int64
	if err := s.db.Locked(ctx, store.Locks{User: r.user.ID}, func(tx *store.Tx) error {
		owned, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM project_members m JOIN projects p ON p.id = m.project_id "+
			"WHERE m.user_id = ? AND m.role = 'owner' AND p.is_personal = FALSE AND p.deleted_at IS NULL", r.user.ID)
		if err != nil {
			return err
		}
		if owned >= s.cfg.MaxProjectsPerUser {
			return fail(403, fmt.Sprintf("You can own up to %d shared projects. Delete one first.", s.cfg.MaxProjectsPerUser))
		}
		if err := uniqueName(ctx, tx, r.user.ID, name, 0); err != nil {
			return err
		}
		slug, err := newSlug(ctx, tx, name)
		if err != nil {
			return err
		}
		id, err = s.db.CreateProject(ctx, tx, name, slug, r.user.ID)
		return err
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "project.create", "project", id, fmt.Sprintf("project=%d name=%s", id, name))
	return s.projectOut(r, 201, id)
}

func (s *Server) projectList(r *request) ([]pyjson.Obj, error) {
	ms, err := store.Memberships(r.Context(), s.db, r.user.ID)
	if err != nil {
		return nil, err
	}
	return s.projectsOut(r.Context(), ms...)
}

func (s *Server) listProjects(r *request) (*response, error) {
	out, err := s.projectList(r)
	if err != nil {
		return nil, err
	}
	return conditional(r, out)
}

func (s *Server) getProject(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	return s.projectOut(r, 200, id)
}

func (s *Server) renameProject(r *request) (*response, error) {
	id, e1 := r.id("project_id")
	name, e2 := projectName(r)
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	if _, err := s.sharedProject(r, id, access{owner: true}); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if err := uniqueName(ctx, s.db, r.user.ID, name, id); err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE projects SET name = ? WHERE id = ?", name, id); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "project.update", "project", id, fmt.Sprintf("project=%d name=%s", id, name))
	return s.projectOut(r, 200, id)
}

func (s *Server) deleteProject(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	if _, err := s.sharedProject(r, id, access{owner: true}); err != nil {
		return nil, err
	}
	ctx := r.Context()
	now := store.Now()
	// Under the lock, no app can be created in the project or moved to it: it would run without any limit.
	if err := s.db.LockProjects(ctx, []int64{id}, func(tx *store.Tx) error {
		n, err := store.Count(ctx, tx, liveApps, id)
		if err != nil {
			return err
		}
		if n > 0 {
			return fail(409, "This project still has apps. Delete them or move them to another project first.")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE projects SET deleted_at = ? WHERE id = ?", now, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE project_invites SET revoked_at = ? WHERE project_id = ? AND accepted_at IS NULL AND revoked_at IS NULL", now, id)
		return err
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "project.delete", "project", id, fmt.Sprintf("project=%d", id))
	return r.noContent()
}

// --- members ---

func (s *Server) listMembers(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	if _, err := s.project(r, id, access{}); err != nil {
		return nil, err
	}
	out, err := s.members(r.Context(), id, 0)
	return &response{status: 200, value: out}, err
}

// members lists a project's members who still have an account, or only the member userID when it isn't 0.
func (s *Server) members(ctx context.Context, id, userID int64) ([]pyjson.Obj, error) {
	where, args := store.SQL("u.status NOT IN ('deleted', 'rejected')"), []any{id}
	if userID != 0 {
		where, args = "m.user_id = ?", append(args, userID)
	}
	rows, err := s.db.QueryContext(ctx, "SELECT m.user_id, u.email, m.role, m.added_at FROM project_members m JOIN users u ON u.id = m.user_id "+
		"WHERE m.project_id = ? AND "+where+" ORDER BY m.added_at, m.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []pyjson.Obj{}
	for rows.Next() {
		var id int64
		var email, role string
		var added store.Time
		if err := rows.Scan(&id, &email, &role, &added); err != nil {
			return nil, err
		}
		out = append(out, pyjson.Obj{{K: "user_id", V: id}, {K: "email", V: email}, {K: "role", V: role}, {K: "added_at", V: added.JSON()}})
	}
	return out, rows.Err()
}

func target(ctx context.Context, q store.Q, projectID, userID int64) (string, error) {
	m, err := store.MembershipOf(ctx, q, projectID, userID)
	if err == nil && m == nil {
		return "", fail(404, "We can't find that member.")
	}
	if err != nil {
		return "", err
	}
	return m.Role, nil
}

// losingOwner runs fn under the project's lock, after checking that the project keeps an owner without this member. The
// member is read again under the lock: a concurrent request may have changed or removed them.
func (s *Server) losingOwner(ctx context.Context, projectID, userID int64, fn func(tx *store.Tx) error) error {
	return s.db.LockProjects(ctx, []int64{projectID}, func(tx *store.Tx) error {
		role, err := target(ctx, tx, projectID, userID)
		if err != nil {
			return err
		}
		if role == "owner" {
			n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM project_members WHERE project_id = ? AND role = 'owner'", projectID)
			if err != nil {
				return err
			}
			if n <= 1 {
				return fail(409, "A project needs at least one owner. Make someone else an owner first.")
			}
		}
		return fn(tx)
	})
}

func (s *Server) changeRole(r *request) (*response, error) {
	id, e1 := r.id("project_id")
	userID, e2 := r.id("user_id")
	m, e3 := pyval.Body(r.body, r.sent)
	role := ""
	if e3 == nil {
		role, _ = m.OneOf("role", true, false, "owner", "member")
		e3 = m.Done()
	}
	if err := pyval.Join(e1, e2, e3); err != nil {
		return nil, err
	}
	if _, err := s.sharedProject(r, id, access{owner: true}); err != nil {
		return nil, err
	}
	ctx := r.Context()
	old, err := target(ctx, s.db, id, userID)
	if err != nil {
		return nil, err
	}
	if old != role {
		set := func(q store.Q) error {
			_, err := q.ExecContext(ctx, "UPDATE project_members SET role = ? WHERE project_id = ? AND user_id = ?", role, id, userID)
			return err
		}
		if role == "member" {
			err = s.losingOwner(ctx, id, userID, func(tx *store.Tx) error { return set(tx) })
		} else {
			err = set(s.db)
		}
		if err != nil {
			return nil, err
		}
		s.db.Audit(ctx, r.user, "", "project.role_change", "project", id, fmt.Sprintf("project=%d user=%d %s->%s", id, userID, old, role))
	}
	out, err := s.members(ctx, id, userID)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fail(404, "We can't find that member.")
	}
	return &response{status: 200, value: out[0]}, nil
}

func (s *Server) dropMember(r *request, id, userID int64) (*response, error) {
	ctx := r.Context()
	if err := s.losingOwner(ctx, id, userID, func(tx *store.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM project_members WHERE project_id = ? AND user_id = ?", id, userID)
		return err
	}); err != nil {
		return nil, err
	}
	detail := fmt.Sprintf("project=%d user=%d", id, userID)
	if userID == r.user.ID {
		detail += " left"
	}
	s.db.Audit(ctx, r.user, "", "project.remove", "project", id, detail)
	return r.noContent()
}

// removeMember: an owner removes anyone; any member may remove themselves, even while the project is suspended.
func (s *Server) removeMember(r *request) (*response, error) {
	id, e1 := r.id("project_id")
	userID, e2 := r.id("user_id")
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	self := userID == r.user.ID
	if _, err := s.sharedProject(r, id, access{owner: !self, allowSuspended: self}); err != nil {
		return nil, err
	}
	return s.dropMember(r, id, userID)
}

func (s *Server) leaveProject(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	if _, err := s.sharedProject(r, id, access{allowSuspended: true}); err != nil {
		return nil, err
	}
	return s.dropMember(r, id, r.user.ID)
}

// --- invites ---

// looksLikeEmail is the router's loose check, not the one signups use: something@something.something, no spaces.
func looksLikeEmail(s string) bool {
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || strings.Contains(domain, "@") || strings.ContainsFunc(s, pyval.Space) || len(domain) < 3 {
		return false
	}
	return strings.Contains(domain[1:len(domain)-1], ".")
}

func inviteOut(i *store.Invite) pyjson.Obj {
	return pyjson.Obj{{K: "id", V: i.ID}, {K: "email", V: null(i.Email)}, {K: "role", V: i.Role}, {K: "created_at", V: i.CreatedAt.JSON()}, {K: "expires_at", V: i.ExpiresAt.JSON()}}
}

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func (s *Server) createInvite(r *request) (*response, error) {
	id, e1 := r.id("project_id")
	email, role := "", "member"
	m, e2 := pyval.Body(r.body, r.sent)
	if e2 == nil {
		if v, ok := m.Str("email", pyval.Str{Nullable: true, Max: 255}); ok {
			if email = strings.ToLower(pyval.Strip(v)); email != "" && !looksLikeEmail(email) {
				m.Refuse("email", "That doesn't look like an email address.")
			}
		}
		if v, ok := m.OneOf("role", false, false, "owner", "member"); ok {
			role = v
		}
		e2 = m.Done(func() string {
			if email == "" && role != "member" {
				return "An invite link can only add a member. To invite an owner, enter their email."
			}
			return ""
		})
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	if _, err := s.sharedProject(r, id, access{owner: true}); err != nil {
		return nil, err
	}
	ctx := r.Context()
	token, now := randomToken(32), store.Now()
	if err := s.db.LockProjects(ctx, []int64{id}, func(tx *store.Tx) error {
		open, err := store.OpenInvites(ctx, tx, id)
		if err != nil {
			return err
		}
		if len(open) >= s.cfg.MaxPendingInvites {
			return fail(403, "This project has too many open invites. Revoke some first.")
		}
		if email != "" {
			n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM project_members m JOIN users u ON u.id = m.user_id WHERE m.project_id = ? AND u.email = ?", id, email)
			if err != nil {
				return err
			}
			if n > 0 {
				return fail(409, "That person is already in this project.")
			}
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO project_invites (project_id, email, token_hash, role, invited_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
			id, sql.NullString{String: email, Valid: email != ""}, tokenHash(token), role, r.user.ID, now, store.At(now.Add(config.InviteTTLDays*24*time.Hour)))
		return err
	}); err != nil {
		return nil, err
	}
	inv, err := store.FindInvite(ctx, s.db, "token_hash = ?", tokenHash(token))
	if err != nil || inv == nil {
		return nil, fmt.Errorf("reading the new invite back: %w", err)
	}
	kind := " link"
	if email != "" {
		kind = " email-bound"
	}
	s.db.Audit(ctx, r.user, "", "project.invite", "project", id, fmt.Sprintf("project=%d invite=%d role=%s%s", id, inv.ID, role, kind))
	return &response{status: 201, value: append(inviteOut(inv), pyjson.KV{K: "token", V: token}, pyjson.KV{K: "path", V: "/invite/" + token})}, nil
}

func (s *Server) listInvites(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	if _, err := s.project(r, id, access{owner: true}); err != nil {
		return nil, err
	}
	open, err := store.OpenInvites(r.Context(), s.db, id)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(open))
	for i, inv := range open {
		out[i] = inviteOut(inv)
	}
	return &response{status: 200, value: out}, nil
}

func (s *Server) revokeInvite(r *request) (*response, error) {
	id, e1 := r.id("project_id")
	inviteID, e2 := r.id("invite_id")
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	if _, err := s.project(r, id, access{owner: true}); err != nil {
		return nil, err
	}
	ctx := r.Context()
	inv, err := store.FindInvite(ctx, s.db, "id = ? AND project_id = ?", inviteID, id)
	if err != nil {
		return nil, err
	}
	if inv == nil || inv.Accepted.Valid || inv.Revoked.Valid {
		return nil, fail(404, "We can't find that invite.")
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE project_invites SET revoked_at = ? WHERE id = ?", store.Now(), inviteID); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "project.invite_revoke", "project", id, fmt.Sprintf("project=%d invite=%d", id, inviteID))
	return r.noContent()
}

func (s *Server) acceptInvite(r *request) (*response, error) {
	ctx, u := r.Context(), r.user
	if err := s.limit.CheckInviteAccept(ctx, clientIP(r.Request), u.ID); err != nil {
		return nil, err
	}
	hash := tokenHash(r.params["token"])
	inv, err := store.FindInvite(ctx, s.db, "token_hash = ?", hash)
	if err != nil {
		return nil, err
	}
	var p *store.Project
	if inv != nil {
		if p, err = store.LiveProject(ctx, s.db, inv.ProjectID); err != nil {
			return nil, err
		}
	}
	dead := fail(410, "This invite has expired or was already used. Ask a project owner for a new one.")
	switch {
	case p == nil:
		return nil, fail(404, "We can't find that invite. Check the link.")
	case inv.Accepted.Valid || inv.Revoked.Valid || !inv.ExpiresAt.After(time.Now()):
		return nil, dead
	case inv.Email.String != "" && inv.Email.String != strings.ToLower(u.Email):
		return nil, fail(403, "This invite was sent to a different email address. Log in with that account.")
	}
	mine, err := store.MembershipOf(ctx, s.db, p.ID, u.ID)
	if err != nil {
		return nil, err
	}
	if err := r.writable(p, mine != nil && mine.Role == "owner"); err != nil {
		return nil, err
	}
	if err := s.db.LockProjects(ctx, []int64{p.ID}, func(tx *store.Tx) error {
		// Read again under the lock: a concurrent request may have just used or revoked this single-use invite.
		now, err := store.FindInvite(ctx, tx, "token_hash = ?", hash)
		if err != nil {
			return err
		}
		if now == nil || now.Accepted.Valid || now.Revoked.Valid {
			return dead
		}
		if m, err := store.MembershipOf(ctx, tx, p.ID, u.ID); err != nil {
			return err
		} else if m != nil {
			return fail(409, "You're already in this project.")
		}
		n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM project_members WHERE project_id = ?", p.ID)
		if err != nil {
			return err
		}
		if n >= s.cfg.MaxProjectMembers {
			return fail(403, "This project is full. Ask an owner to remove someone first.")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE project_invites SET accepted_at = ? WHERE id = ?", store.Now(), inv.ID); err != nil {
			return err
		}
		return store.AddMember(ctx, tx, p.ID, u.ID, inv.Role)
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, u, "", "project.join", "project", p.ID, fmt.Sprintf("project=%d role=%s invite=%d", p.ID, inv.Role, inv.ID))
	return s.projectOut(r, 200, p.ID)
}
