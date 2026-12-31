package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Projects, suspensions and the audit log, as administrators see them. Port of app/routers/admin.py.

func number(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func (s *Server) projectCounts(ctx context.Context, ps []*store.Project) (apps, members map[int64]int, err error) {
	ids := make([]int64, len(ps))
	for i, p := range ps {
		ids[i] = p.ID
	}
	if members, err = store.CountBy(ctx, s.db, memberCounts, ids); err != nil {
		return nil, nil, err
	}
	apps, err = store.CountBy(ctx, s.db, appCounts, ids)
	return apps, members, err
}

type idText struct {
	id   int64
	text string
}

func (i *idText) fields() []any { return []any{&i.id, &i.text} }

// emails finds the addresses of accounts, deleted ones included.
func (s *Server) emails(ctx context.Context, ids []int64) (map[int64]any, error) {
	in, args := store.In(ids)
	rows, err := store.List(ctx, s.db, (*idText).fields, "SELECT id, email FROM users WHERE id IN "+in, args...)
	out := make(map[int64]any, len(rows))
	for _, r := range rows {
		out[r.id] = r.text
	}
	return out, err
}

func projectIDs(ps []*store.Project) []int64 {
	ids := make([]int64, len(ps))
	for i, p := range ps {
		ids[i] = p.ID
	}
	return ids
}

// ownersOf names the people to tell about each app: the owners of its project, or who created it.
func (s *Server) ownersOf(ctx context.Context, apps ...*store.App) (map[int64]any, error) {
	var projects, creators []int64
	for _, a := range apps {
		if creators = append(creators, a.OwnerID); a.ProjectID.Valid {
			projects = append(projects, a.ProjectID.Int64)
		}
	}
	owners, err1 := s.ownerEmails(ctx, projects)
	created, err2 := s.emails(ctx, creators)
	out := make(map[int64]any, len(apps))
	for _, a := range apps {
		if out[a.ID] = created[a.OwnerID]; a.ProjectID.Valid && len(owners[a.ProjectID.Int64]) > 0 {
			out[a.ID] = strings.Join(owners[a.ProjectID.Int64], ", ")
		}
	}
	return out, errors.Join(err1, err2)
}

// ownerEmails lists each project's owners who still have an account, by address.
func (s *Server) ownerEmails(ctx context.Context, ids []int64) (map[int64][]string, error) {
	in, args := store.In(ids)
	rows, err := store.List(ctx, s.db, (*idText).fields, "SELECT m.project_id, u.email FROM project_members m JOIN users u ON u.id = m.user_id "+
		"WHERE m.project_id IN "+in+" AND m.role = 'owner' AND u.status NOT IN ('deleted', 'rejected') ORDER BY u.email", args...)
	out := map[int64][]string{}
	for _, r := range rows {
		out[r.id] = append(out[r.id], r.text)
	}
	return out, err
}

func (s *Server) adminProjectsOut(ctx context.Context, ps ...*store.Project) ([]pyjson.Obj, error) {
	apps, members, err := s.projectCounts(ctx, ps)
	if err != nil {
		return nil, err
	}
	owners, err := s.ownerEmails(ctx, projectIDs(ps))
	if err != nil {
		return nil, err
	}
	var admins []int64
	for _, p := range ps {
		if p.SuspendedBy.Valid {
			admins = append(admins, p.SuspendedBy.Int64)
		}
	}
	by, err := s.emails(ctx, admins)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(ps))
	for i, p := range ps {
		limit, err := s.projectAppLimit(ctx, s.db, p)
		if err != nil {
			return nil, err
		}
		out[i] = pyjson.Obj{{K: "id", V: p.ID}, {K: "name", V: p.Name}, {K: "slug", V: p.Slug}, {K: "is_personal", V: p.Personal},
			{K: "app_count", V: apps[p.ID]}, {K: "member_count", V: members[p.ID]}, {K: "owner_emails", V: owners[p.ID]}, {K: "app_limit", V: number(p.AppLimit)},
			{K: "app_limit_effective", V: limit}, {K: "status", V: p.Status}, {K: "suspended_reason", V: null(p.Reason)},
			{K: "suspended_at", V: p.SuspendedAt.JSON()}, {K: "suspended_by_email", V: by[p.SuspendedBy.Int64]}, {K: "kaisen_uploads_enabled", V: p.Uploads},
			{K: "kaisen_web_search_enabled", V: p.WebSearch}, {K: "kaisen_browser_errors_enabled", V: p.BrowserErrors}}
	}
	return out, nil
}

func (s *Server) changedProject(r *request, id int64, action, detail string) (*response, error) {
	s.db.Audit(r.Context(), r.user, "", action, "project", id, detail)
	p, err := s.liveProject(r.Context(), id)
	if err != nil {
		return nil, err
	}
	out, err := s.adminProjectsOut(r.Context(), p)
	if err != nil {
		return nil, err
	}
	return &response{status: 200, value: out[0]}, nil
}

func (s *Server) liveProject(ctx context.Context, id int64) (*store.Project, error) {
	p, err := store.LiveProject(ctx, s.db, id)
	if err == nil && p == nil {
		return nil, fail(404, noProject)
	}
	return p, err
}

const projectsPage, projectsPageMax = 25, 100

// adminListProjects without parameters is the plain list of shared projects; any parameter switches to pages.
func (s *Server) adminListProjects(r *request) (*response, error) {
	m := pyval.Query(r.URL.RawQuery)
	q, a := m.Str("q", pyval.Str{Max: 100})
	limit, b := m.Int("limit", false, false, 1, projectsPageMax)
	offset, c := m.Int("offset", false, false, 0, 0)
	personal, d := m.Bool("include_personal", false, false)
	if err := m.Done(); err != nil {
		return nil, err
	}
	where, args := store.SQL("WHERE p.deleted_at IS NULL"), []any{}
	if !personal {
		where += " AND p.is_personal = FALSE"
	}
	if q = strings.ToLower(pyval.Strip(q)); q != "" {
		like := "%" + strings.NewReplacer("|", "||", "%", "|%", "_", "|_").Replace(q) + "%"
		where += " AND (LOWER(p.name) LIKE ? ESCAPE '|' OR p.id IN (SELECT m.project_id FROM project_members m JOIN users u ON u.id = m.user_id " +
			"WHERE m.role = 'owner' AND LOWER(u.email) LIKE ? ESCAPE '|'))"
		args = append(args, like, like)
	}
	ctx := r.Context()
	total, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM projects p "+where, args...)
	if err != nil {
		return nil, err
	}
	paged := a || b || c || d
	where += " ORDER BY p.id"
	if limit == 0 {
		limit = projectsPage
	}
	if paged {
		where += " LIMIT ? OFFSET ?"
		args = append(args, limit, offset)
	}
	ps, err := store.Projects(ctx, s.db, where, args...)
	if err != nil {
		return nil, err
	}
	items, err := s.adminProjectsOut(ctx, ps...)
	if err != nil {
		return nil, err
	}
	r.header.Set("X-Total-Count", strconv.Itoa(total))
	if !paged {
		return &response{status: 200, value: items}, nil
	}
	return &response{status: 200, value: pyjson.Obj{{K: "items", V: items}, {K: "total", V: total}, {K: "limit", V: limit}, {K: "offset", V: offset}}}, nil
}

func featuresOut(p *store.Project) *response {
	return &response{status: 200, value: pyjson.Obj{{K: "project_id", V: p.ID}, {K: "name", V: p.Name}, {K: "kaisen_web_search", V: p.WebSearch},
		{K: "kaisen_uploads", V: p.Uploads}, {K: "kaisen_browser_errors", V: p.BrowserErrors}}}
}

func (s *Server) getFeatures(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	p, err := s.liveProject(r.Context(), id)
	if err != nil {
		return nil, err
	}
	return featuresOut(p), nil
}

// putFeatures turns Kaisen features on or off for one project. A flag that isn't sent stays as it is.
func (s *Server) putFeatures(r *request) (*response, error) {
	id, e1 := r.id("project_id")
	type flag struct{ on, sent bool }
	var web, uploads, browser flag
	m, e2 := pyval.Body(r.body, r.sent)
	if e2 == nil {
		web.on, web.sent = m.Bool("kaisen_web_search", false, true)
		uploads.on, uploads.sent = m.Bool("kaisen_uploads", false, true)
		browser.on, browser.sent = m.Bool("kaisen_browser_errors", false, true)
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	p, err := s.liveProject(ctx, id)
	if err != nil {
		return nil, err
	}
	changes := []struct {
		flag
		field  *bool
		action string
	}{{uploads, &p.Uploads, "kaisen.uploads_flag"}, {browser, &p.BrowserErrors, "kaisen.browser_errors_flag"}, {web, &p.WebSearch, "kaisen.web_search_flag"}}
	for _, c := range changes {
		if c.sent {
			*c.field = c.on
		}
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE projects SET kaisen_uploads_enabled = ?, kaisen_browser_errors_enabled = ?, kaisen_web_search_enabled = ? WHERE id = ?",
		p.Uploads, p.BrowserErrors, p.WebSearch, id); err != nil {
		return nil, err
	}
	for _, c := range changes {
		if c.sent {
			s.db.Audit(ctx, r.user, "", c.action, "project", id, fmt.Sprintf("project=%d enabled=%s", id, pyStr(c.on)))
		}
	}
	return featuresOut(p), nil
}

// patchProject overrides a shared project's app limit; null goes back to the default.
func (s *Server) patchProject(r *request) (*response, error) {
	id, e1 := r.id("project_id")
	var limit any
	var n int64
	m, e2 := pyval.Body(r.body, r.sent)
	if e2 == nil {
		var ok bool
		if n, ok = m.Int("app_limit", false, true, 0, 0); ok {
			limit = n
		}
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	p, err := s.liveProject(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.Personal {
		return nil, fail(409, "A personal project follows its owner's app limit. Change it on the user.")
	}
	if n > int64(s.set.Int(ctx, "max_apps_per_user")) {
		return nil, fail(422, overLimit)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE projects SET app_limit = ? WHERE id = ?", limit, id); err != nil {
		return nil, err
	}
	shown := "None"
	if limit != nil {
		shown = strconv.FormatInt(n, 10)
	}
	return s.changedProject(r, id, "project.update", fmt.Sprintf("project=%d app_limit=%s", id, shown))
}

// adminOwned reports whether a platform administrator owns or co-owns the project.
func (s *Server) adminOwned(ctx context.Context, projectID int64) (bool, error) {
	n, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM project_members m JOIN users u ON u.id = m.user_id "+
		"WHERE m.project_id = ? AND m.role = 'owner' AND u.role = 'platform_admin'", projectID)
	return n > 0, err
}

func (s *Server) suspendProject(r *request) (*response, error) {
	id, e1 := r.id("project_id")
	reason, e2 := r.reason(true)
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	p, err := s.liveProject(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.viaKey {
		if p.Personal {
			owner, err := s.db.UserByID(ctx, p.CreatedBy)
			if err != nil {
				return nil, err
			}
			if err := r.guardTarget(owner, false); err != nil {
				return nil, err
			}
		}
		owned, err := s.adminOwned(ctx, id)
		if err != nil {
			return nil, err
		}
		if owned {
			return nil, fail(409, "This is owned or co-owned by a platform admin, so stopping it needs a web login, not an API key.")
		}
	}
	if p.Status == "suspended" && !p.ByUser {
		return nil, fail(409, "This project is already suspended. Refresh the list.")
	}
	if err := s.keyStopGate(r); err != nil {
		return nil, err
	}
	var n int
	if err := s.db.Tx(ctx, func(tx *store.Tx) error {
		// Suspended only because its owner is: take it over, so unsuspending the user no longer lifts it.
		if _, err := tx.ExecContext(ctx, "UPDATE apps SET suspended_via = 'project', suspended_reason = ? WHERE project_id = ? AND deleted_at IS NULL "+
			"AND status = 'suspended' AND suspended_via = 'user'", reason, id); err != nil {
			return err
		}
		n, err = s.db.SuspendProject(ctx, tx, id, store.Stop{By: r.user.ID, Reason: reason}, false, nil)
		return err
	}); err != nil {
		return nil, err
	}
	return s.changedProject(r, id, "project.suspend", fmt.Sprintf("%s project=%d apps=%d reason=%s", r.via(), id, n, reason))
}

func (s *Server) unsuspendProject(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	p, err := s.liveProject(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.Status != "suspended" {
		return nil, fail(409, "This project isn't suspended. Refresh the list.")
	}
	if p.ByUser {
		return nil, fail(409, "This project is suspended because its owner's account is. Unsuspend the user instead.")
	}
	var owner *store.User
	if p.Personal {
		if owner, err = s.db.UserByID(ctx, p.CreatedBy); err != nil {
			return nil, err
		}
	}
	if owner != nil && owner.Status == "suspended" { // hand it back to the account's suspension instead of restarting it
		if err := s.db.Tx(ctx, func(tx *store.Tx) error {
			if _, err := tx.ExecContext(ctx, "UPDATE projects SET suspended_by_user = TRUE, suspended_reason = ?, suspended_by = ?, suspended_at = ? WHERE id = ?",
				owner.SuspendedReason, owner.SuspendedBy, owner.SuspendedAt, id); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "UPDATE apps SET suspended_via = 'user', suspended_reason = ? WHERE project_id = ? AND deleted_at IS NULL "+
				"AND status = 'suspended' AND suspended_via = 'project'", owner.SuspendedReason, id)
			return err
		}); err != nil {
			return nil, err
		}
		return s.changedProject(r, id, "project.unsuspend", fmt.Sprintf("project=%d apps=0 (owner still suspended)", id))
	}
	var n int
	if err := s.db.Tx(ctx, func(tx *store.Tx) error {
		n, err = store.UnsuspendProject(ctx, tx, id, "project")
		return err
	}); err != nil {
		return nil, err
	}
	return s.changedProject(r, id, "project.unsuspend", fmt.Sprintf("project=%d apps=%d", id, n))
}

// --- everything that is suspended ---

// suspension is one entry of GET /admin/suspensions. A field that doesn't apply to its type stays null.
type suspension struct {
	kind   string
	id     int64
	name   string
	reason sql.NullString
	at     store.Time
	by     sql.NullInt64

	owner, projectID, project, causeType, causeID any
	apps, via, personal                           any
	userID, keyName, keyScope, all                any
}

func (s *Server) listSuspensions(r *request) (*response, error) {
	ctx := r.Context()
	var all []*suspension
	for _, part := range []func(context.Context) ([]*suspension, error){s.suspendedUsers, s.suspendedProjects, s.suspendedApps, s.disabledKeys} {
		es, err := part(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, es...)
	}
	slices.SortStableFunc(all, func(a, b *suspension) int { return b.at.Compare(a.at.Time) }) // newest first; no time sorts last
	var admins []int64
	for _, e := range all {
		if e.by.Valid {
			admins = append(admins, e.by.Int64)
		}
	}
	by, err := s.emails(ctx, admins)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(all))
	for i, e := range all {
		out[i] = pyjson.Obj{{K: "type", V: e.kind}, {K: "id", V: e.id}, {K: "name", V: e.name}, {K: "owner_email", V: e.owner}, {K: "project_id", V: e.projectID},
			{K: "project_name", V: e.project}, {K: "reason", V: null(e.reason)}, {K: "suspended_at", V: e.at.JSON()}, {K: "suspended_by_id", V: number(e.by)},
			{K: "suspended_by_email", V: by[e.by.Int64]}, {K: "cause_type", V: e.causeType}, {K: "cause_id", V: e.causeID}, {K: "app_count", V: e.apps},
			{K: "via", V: e.via}, {K: "is_personal", V: e.personal}, {K: "user_id", V: e.userID}, {K: "key_name", V: e.keyName}, {K: "key_scope", V: e.keyScope},
			{K: "suspend_all", V: e.all}}
	}
	return &response{status: 200, value: out}, nil
}

func (s *Server) suspendedUsers(ctx context.Context) ([]*suspension, error) {
	us, err := s.db.Users(ctx, "status = 'suspended'")
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(us))
	for i, u := range us {
		ids[i] = u.ID
	}
	apps, err := store.CountBy(ctx, s.db, ownAppCounts, ids)
	if err != nil {
		return nil, err
	}
	// what "suspend everything" stopped and restore-all would lift
	kills, err := store.CountBy(ctx, s.db, "SELECT uid, COUNT(*) FROM ("+
		"SELECT suspended_kill_user_id AS uid FROM projects WHERE status = 'suspended' AND deleted_at IS NULL UNION ALL "+
		"SELECT user_id AS uid FROM api_keys WHERE disabled_via = 'user' AND disabled_at IS NOT NULL AND revoked_at IS NULL) k WHERE uid IN (%) GROUP BY uid", ids)
	if err != nil {
		return nil, err
	}
	out := make([]*suspension, len(us))
	for i, u := range us {
		out[i] = &suspension{kind: "user", id: u.ID, name: u.Email, reason: u.SuspendedReason, at: u.SuspendedAt, by: u.SuspendedBy,
			apps: apps[u.ID], all: kills[u.ID] > 0}
	}
	return out, nil
}

// suspendedProjects leaves out personal projects that are suspended only because their owner is: the user is listed.
func (s *Server) suspendedProjects(ctx context.Context) ([]*suspension, error) {
	ps, err := store.Projects(ctx, s.db, "WHERE p.deleted_at IS NULL AND p.status = 'suspended' AND p.suspended_by_user = FALSE ORDER BY p.id")
	if err != nil {
		return nil, err
	}
	apps, _, err := s.projectCounts(ctx, ps)
	if err != nil {
		return nil, err
	}
	owners, err := s.ownerEmails(ctx, projectIDs(ps))
	if err != nil {
		return nil, err
	}
	out := make([]*suspension, len(ps))
	for i, p := range ps {
		out[i] = &suspension{kind: "project", id: p.ID, name: p.Name, reason: p.Reason, at: p.SuspendedAt, by: p.SuspendedBy,
			apps: apps[p.ID], personal: p.Personal}
		if o := owners[p.ID]; len(o) > 0 {
			out[i].owner = o[0]
		}
	}
	return out, nil
}

func (s *Server) suspendedApps(ctx context.Context) ([]*suspension, error) {
	type row struct {
		e                  suspension
		creator            int64
		email              string
		projectID, ownedBy sql.NullInt64
		project, via       sql.NullString
		personal           sql.NullBool
	}
	rows, err := store.List(ctx, s.db, func(r *row) []any {
		return []any{&r.e.id, &r.e.name, &r.e.reason, &r.e.at, &r.e.by, &r.via, &r.creator, &r.email, &r.projectID, &r.project, &r.personal, &r.ownedBy}
	}, "SELECT a.id, a.name, a.suspended_reason, a.suspended_at, a.suspended_by, a.suspended_via, a.owner_id, u.email, a.project_id, p.name, p.is_personal, "+
		"p.created_by FROM apps a JOIN users u ON u.id = a.owner_id LEFT JOIN projects p ON p.id = a.project_id "+
		"WHERE a.deleted_at IS NULL AND a.status = 'suspended' ORDER BY a.id")
	if err != nil {
		return nil, err
	}
	out := make([]*suspension, len(rows))
	for i, r := range rows {
		e := &r.e
		e.kind, e.owner, e.projectID, e.project, e.via = "app", r.email, number(r.projectID), null(r.project), null(r.via)
		switch r.via.String { // what stopped it, so the page can nest it there
		case "project":
			e.causeType, e.causeID = "project", number(r.projectID)
		case "user":
			e.causeType, e.causeID = "user", r.creator
			if r.personal.Bool {
				e.causeID = r.ownedBy.Int64
			}
		}
		out[i] = e
	}
	return out, nil
}

func (s *Server) disabledKeys(ctx context.Context) ([]*suspension, error) {
	keys, err := s.db.KeysWhere(ctx, "disabled_at IS NOT NULL AND revoked_at IS NULL ORDER BY id")
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(keys))
	for i, k := range keys {
		ids[i] = k.UserID
	}
	owners, err := s.emails(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]*suspension, len(keys))
	for i, k := range keys {
		out[i] = &suspension{kind: "api_key", id: k.ID, name: k.Prefix, reason: k.DisabledReason, at: k.Disabled, by: k.DisabledBy,
			owner: owners[k.UserID], userID: k.UserID, keyName: null(k.Name), keyScope: k.Scope, via: null(k.DisabledVia)}
	}
	return out, nil
}

// --- the audit log ---

type auditRow struct {
	id                                int64
	at                                store.Time
	actor, targetType, target, detail sql.NullString
	action                            string
}

func (s *Server) auditRows(ctx context.Context, below int64, n int) ([]*auditRow, error) {
	return store.List(ctx, s.db, func(a *auditRow) []any {
		return []any{&a.id, &a.at, &a.actor, &a.action, &a.targetType, &a.target, &a.detail}
	}, "SELECT id, at, actor_email, action, target_type, target_id, detail FROM audit_log WHERE id < ? ORDER BY id DESC LIMIT ?", below, n)
}

func (a *auditRow) json() pyjson.Obj {
	return pyjson.Obj{{K: "id", V: a.id}, {K: "at", V: a.at.JSON()}, {K: "actor_email", V: null(a.actor)}, {K: "action", V: a.action},
		{K: "target_type", V: null(a.targetType)}, {K: "target_id", V: null(a.target)}, {K: "detail", V: null(a.detail)}}
}

func (s *Server) listAudit(r *request) (*response, error) {
	m := pyval.Query(r.URL.RawQuery)
	limit, ok := m.Int("limit", false, false, 1, 1000)
	if err := m.Done(); err != nil {
		return nil, err
	}
	if !ok {
		limit = 100
	}
	rows, err := s.auditRows(r.Context(), math.MaxInt32, int(limit))
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(rows))
	for i, a := range rows {
		out[i] = a.json()
	}
	return &response{status: 200, value: out}, nil
}

const auditExportMax, auditBatch = 50_000, 1000

// exportAudit downloads the newest rows as CSV or JSON. They are read and sent in batches, so memory stays flat.
func (s *Server) exportAudit(r *request) (*response, error) {
	m := pyval.Query(r.URL.RawQuery)
	format, ok := m.OneOf("format", false, false, "csv", "json")
	if err := m.Done(); err != nil {
		return nil, err
	}
	media, encode := "text/csv; charset=utf-8", auditCSV
	if !ok {
		format = "csv"
	} else if format == "json" {
		media, encode = "application/json", auditJSON
	}
	ctx := r.Context()
	var newest sql.NullInt64
	if err := s.db.QueryRowContext(ctx, "SELECT MAX(id) FROM audit_log").Scan(&newest); err != nil {
		return nil, err
	}
	n, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM audit_log WHERE id <= ?", newest.Int64)
	if err != nil {
		return nil, err
	}
	// Recorded before the download starts, so it isn't part of it.
	s.db.Audit(ctx, r.user, "", "audit.export", "audit", nil, fmt.Sprintf("format=%s rows=%d", format, min(n, auditExportMax)))
	r.header.Set("Content-Type", media)
	r.header.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="picopaas-audit-%s.%s"`, time.Now().UTC().Format("20060102"), format))
	return &response{status: 200, stream: func(w io.Writer) error {
		return encode(w, func(yield func(*auditRow) error) error {
			for below, left := newest.Int64+1, auditExportMax; left > 0; {
				rows, err := s.auditRows(ctx, below, min(auditBatch, left))
				if err != nil {
					return err
				}
				for _, a := range rows {
					if err := yield(a); err != nil {
						return err
					}
					below = a.id
				}
				if left -= len(rows); len(rows) < auditBatch {
					break
				}
			}
			return nil
		})
	}}, nil
}

func auditJSON(w io.Writer, each func(func(*auditRow) error) error) error {
	before, after := "[\n", "[]"
	if err := each(func(a *auditRow) error {
		b, err := pyjson.Marshal(a.json(), pyjson.Default)
		if err == nil {
			_, err = io.WriteString(w, before+string(b))
		}
		before, after = ",\n", "\n]"
		return err
	}); err != nil {
		return err
	}
	_, err := io.WriteString(w, after)
	return err
}

func auditCSV(w io.Writer, each func(func(*auditRow) error) error) error {
	if _, err := io.WriteString(w, "id,at,actor_email,action,target_type,target_id,detail\r\n"); err != nil {
		return err
	}
	return each(func(a *auditRow) error {
		o := a.json()
		cells := make([]string, len(o))
		for i, kv := range o {
			if kv.V != nil {
				cells[i] = cell(fmt.Sprint(kv.V))
			}
		}
		_, err := io.WriteString(w, strings.Join(cells, ",")+"\r\n")
		return err
	})
}

// cell quotes a CSV value when it needs it, and keeps a spreadsheet from running it as a formula.
func cell(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		v = "'" + v
	}
	if strings.ContainsAny(v, ",\"\r\n") {
		v = `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
	}
	return v
}
