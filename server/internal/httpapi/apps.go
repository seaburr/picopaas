package httpapi

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/domains"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Apps as their owners see them. Port of app/routers/apps.py; creating and changing them is in appwrite.go, and what the
// buttons on an app's pages do is in ops.go and usage.go.

// masked stands in for a secret's value, which the API never returns.
const masked = "********"

const (
	noApp       = "We can't find that app. It may have been deleted."
	domainTaken = "That domain is already attached to another app."
)

// app finds a live app the caller may manage. A write also needs its project not to be suspended.
func (s *Server) app(r *request, id int64) (*store.App, error) { return s.memberApp(r, id, noApp) }

// memberApp is app with the text for one that isn't there.
func (s *Server) memberApp(r *request, id int64, missing string) (*store.App, error) {
	return s.memberAppIf(r, id, missing, safeMethod(r.Method))
}

// memberAppIf is memberApp, where the app may also be in a suspended project if frozen is true.
func (s *Server) memberAppIf(r *request, id int64, missing string, frozen bool) (*store.App, error) {
	ctx := r.Context()
	a, err := store.FindApp(ctx, s.db, "id = ? AND "+store.MemberApps, id, r.user.ID, r.user.ID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, fail(404, missing)
	}
	if a.ProjectID.Valid && !frozen {
		m, err := store.MembershipOf(ctx, s.db, a.ProjectID.Int64, r.user.ID)
		if err != nil {
			return nil, err
		}
		if m == nil { // removed from the project a moment ago
			return nil, fail(404, missing)
		}
		if err := r.writable(&m.Project, m.Role == "owner"); err != nil {
			return nil, err
		}
	}
	return a, nil
}

const appSuspended = "This app is suspended by an administrator, so it can't be changed. Contact an administrator to get it restored."

// runningApp is app for changes that an app suspended on its own refuses too.
func (s *Server) runningApp(r *request, id int64) (*store.App, error) {
	a, err := s.app(r, id)
	if err == nil && a.Status == "suspended" {
		return nil, fail(403, appSuspended)
	}
	return a, err
}

// onApp parses the path's app id and finds the app, for the actions without a body.
func onApp(fn func(*Server, *request, *store.App) (*response, error)) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		id, err := r.id("app_id")
		if err != nil {
			return nil, err
		}
		a, err := s.app(r, id)
		if err != nil {
			return nil, err
		}
		return fn(s, r, a)
	}
}

func usageOut(u *store.Usage, limit int64) any {
	if u == nil {
		return nil
	}
	return pyjson.Obj{{K: "size_bytes", V: u.Size}, {K: "limit_bytes", V: limit}, {K: "over_quota", V: u.Over}}
}

func volumeOut(a *store.App) any {
	if !a.VolumeGi.Valid {
		return nil
	}
	mount := a.VolumeMount.String
	if mount == "" {
		mount = config.VolumeDefaultMount
	}
	return pyjson.Obj{{K: "size_gi", V: a.VolumeGi.Int64}, {K: "mount_path", V: mount}, {K: "phase", V: null(a.VolumePhase)}}
}

// platformHost is the full address of the subdomain an administrator gave the app.
func (s *Server) platformHost(a *store.App) any {
	if a.Label.String == "" {
		return nil
	}
	return a.Label.String + "." + s.cfg.AppDomain
}

func (s *Server) envOut(v *store.AppView) []pyjson.Obj {
	out := make([]pyjson.Obj, len(v.Env))
	for i, e := range v.Env {
		plain, err := s.secrets.Decrypt(e.Token)
		bad := err != nil || !utf8.ValidString(plain)
		if bad { // the platform's key changed: the owner has to type the value again
			slog.Warn("an env var can't be decrypted", "app", v.ID, "key", e.Key)
			plain = ""
		}
		if e.Secret {
			plain = masked
		}
		out[i] = pyjson.Obj{{K: "key", V: e.Key}, {K: "value", V: plain}, {K: "is_secret", V: e.Secret}, {K: "undecryptable", V: bad}}
	}
	return out
}

func (s *Server) domainOut(a *store.App) any {
	if a.Domain.String == "" {
		return nil
	}
	status := a.DomainStatus.String
	if status == "" {
		status = "pending"
	}
	return pyjson.Obj{{K: "host", V: a.Domain.String}, {K: "status", V: status}, {K: "verified_at", V: a.DomainVerified.JSON()}, {K: "error", V: null(a.DomainError)},
		{K: "challenge_host", V: domains.Challenge(s.cfg, a.Domain.String)}, {K: "challenge_token", V: a.DomainToken.String}, {K: "cname_target", V: s.cfg.CNAMETarget}}
}

func (s *Server) appOut(ctx context.Context, v *store.AppView) pyjson.Obj {
	const mib, gib = 1 << 20, 1 << 30
	limits := s.rules.Effective(ctx, v.App)
	described, _ := s.rules.Describe(ctx, v.App)
	var updateError, reason, alert, volume any
	if !v.UpdateErrorDismissed {
		updateError = null(v.UpdateError)
	}
	if v.Status == "error" {
		reason = null(v.Reason)
	}
	if e := v.CurrentAlert(); e != nil {
		alert = pyjson.Obj{{K: "id", V: e.ID}, {K: "dismissed_at", V: nil}, {K: "at", V: e.At.JSON()}, {K: "kind", V: e.Kind}, {K: "message", V: e.Message}}
	}
	if size := v.VolumeGi.Int64 * gib; size != 0 && v.VolumeUsed.Valid {
		volume = usageOut(&store.Usage{Size: v.VolumeUsed.Int64, Over: v.VolumeUsed.Int64 >= size}, size)
	}
	status := v.Status
	if v.Sleeping && status == "pending" {
		status = "sleeping"
	}
	return pyjson.Obj{{K: "id", V: v.ID}, {K: "owner_id", V: v.OwnerID}, {K: "project_id", V: number(v.ProjectID)}, {K: "kaisen_build_id", V: number(v.BuildID)},
		{K: "name", V: v.Name}, {K: "hostname", V: v.Hostname + "." + s.cfg.AppDomain}, {K: "image", V: v.Image}, {K: "image_digest", V: null(v.Digest)},
		{K: "auto_update", V: v.AutoUpdate}, {K: "image_checked_at", V: v.ImageCheckedAt.JSON()}, {K: "image_update_error", V: updateError},
		{K: "running_since", V: nil}, // only getApp asks the cluster
		{K: "port", V: v.Port}, {K: "want_db", V: v.WantDB}, {K: "db_engine", V: v.Engine}, {K: "want_storage", V: v.WantStorage},
		{K: "allow_sensitive_paths", V: v.SensitivePaths}, {K: "health_check_enabled", V: v.HealthCheck}, {K: "health_check_path", V: v.HealthPath},
		{K: "health_check_timeout_seconds", V: number(v.HealthTimeout)}, {K: "replicas", V: v.Replicas}, {K: "volume", V: volumeOut(v.App)},
		{K: "status", V: status}, {K: "sleeping", V: v.Sleeping}, {K: "updating", V: v.Updating()}, {K: "status_detail", V: null(v.Detail)},
		{K: "status_reason", V: reason}, {K: "retry_at", V: v.RetryAt().JSON()}, {K: "created_at", V: v.CreatedAt.JSON()}, {K: "last_event", V: alert},
		{K: "resources", V: described},
		{K: "quota", V: pyjson.Obj{{K: "db", V: usageOut(v.Database, limits.DBQuotaMB*mib)}, {K: "storage", V: usageOut(v.Storage, limits.StorageQuotaMB*mib)}, {K: "volume", V: volume}}},
		{K: "custom_domain", V: s.domainOut(v.App)}, {K: "platform_subdomain", V: null(v.Label)}, {K: "platform_host", V: s.platformHost(v.App)}, {K: "env", V: s.envOut(v)}}
}

func (s *Server) appsOut(ctx context.Context, apps ...*store.App) ([]pyjson.Obj, error) {
	views, err := store.Views(ctx, s.db, apps)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(views))
	for i, v := range views {
		out[i] = s.appOut(ctx, v)
	}
	return out, nil
}

// changedApp answers with the app as it is now.
func (s *Server) changedApp(ctx context.Context, id int64) (*response, error) {
	out, err := s.appNow(ctx, id)
	if err != nil {
		return nil, err
	}
	return &response{status: 200, value: out}, nil
}

func (s *Server) appNow(ctx context.Context, id int64) (pyjson.Obj, error) {
	a, err := store.FindApp(ctx, s.db, "id = ?", id)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, fail(404, noApp)
	}
	out, err := s.appsOut(ctx, a)
	if err != nil {
		return nil, err
	}
	return out[0], nil
}

func (s *Server) listApps(r *request) (*response, error) {
	m := pyval.Query(r.URL.RawQuery)
	project, one := m.ID("project_id", false, false)
	if err := m.Done(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	where, args := store.SQL(store.MemberApps), []any{r.user.ID, r.user.ID}
	if one {
		if _, err := s.project(r, project, access{}); err != nil {
			return nil, err
		}
		where, args = where+" AND project_id = ?", append(args, project)
	}
	apps, err := store.Apps(ctx, s.db, where+" ORDER BY created_at DESC, id DESC", args...)
	if err != nil {
		return nil, err
	}
	out, err := s.appsOut(ctx, apps...)
	if err != nil {
		return nil, err
	}
	return conditional(r, out)
}

func (s *Server) getApp(r *request, a *store.App) (*response, error) {
	out, err := s.appsOut(r.Context(), a)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(out[0], func(kv pyjson.KV) bool { return kv.K == "running_since" })
	out[0][i].V = s.runningSince(r.Context(), a)
	return conditional(r, out[0])
}

// limitError explains that a project is full.
func limitError(p *store.Project, limit int) error {
	s := "s"
	if limit == 1 {
		s = ""
	}
	if p.Personal {
		return fail(403, fmt.Sprintf("You've reached your limit of %d app%s. Delete one, or ask an administrator to raise your limit.", limit, s))
	}
	return fail(403, fmt.Sprintf("This project has reached its limit of %d app%s. Delete one, or ask an administrator to raise this project's limit.", limit, s))
}

// checkRoom refuses another app in a project that is full.
func (s *Server) checkRoom(ctx context.Context, q store.Q, p *store.Project) error {
	limit, err := s.projectAppLimit(ctx, q, p)
	if err != nil {
		return err
	}
	n, err := store.Count(ctx, q, liveApps, p.ID)
	if err == nil && n >= limit {
		return limitError(p, limit)
	}
	return err
}

// roomForApp runs fn under the project's lock once the project has room for another app and still takes changes from the
// caller. volume says that fn may add a volume.
func (s *Server) roomForApp(r *request, p *store.Project, volume bool, fn func(*store.Tx) error) error {
	ctx := s.set.Hold(r.Context())
	return s.db.Locked(ctx, store.Locks{Platform: volume, Projects: []int64{p.ID}}, func(tx *store.Tx) error {
		m, err := store.MembershipOf(ctx, tx, p.ID, r.user.ID)
		if err != nil {
			return err
		}
		if m == nil {
			return fail(404, noProject)
		}
		if err := r.writable(&m.Project, m.Role == "owner"); err != nil {
			return err
		}
		if err := s.checkRoom(ctx, tx, &m.Project); err != nil {
			return err
		}
		return fn(tx)
	})
}

func (s *Server) moveApp(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var to int64
	if e2 == nil {
		to, _ = m.ID("project_id", true, false)
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.runningApp(r, id)
	if err != nil {
		return nil, err
	}
	if !a.ProjectID.Valid {
		return nil, fail(409, "This app isn't in a project yet; try again in a moment.")
	}
	from := a.ProjectID.Int64
	if _, err := s.project(r, from, access{owner: true}); err != nil {
		return nil, err
	}
	target, err := s.project(r, to, access{owner: true})
	if err != nil {
		return nil, err
	}
	if to == from {
		return nil, fail(409, "The app is already in that project.")
	}
	ctx := r.Context()
	n, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM apps WHERE project_id = ? AND name = ? AND deleted_at IS NULL", to, a.Name)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, fail(409, "That project already has an app with this name. Rename one first.")
	}
	if err := s.roomForApp(r, &target.Project, false, func(tx *store.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE apps SET project_id = ? WHERE id = ?", to, id)
		return err
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.move", "app", id, fmt.Sprintf("from_project=%d to_project=%d", from, to))
	return s.changedApp(ctx, id)
}

func (s *Server) deleteApp(r *request, a *store.App) (*response, error) {
	if a.Status == "suspended" { // deleting and creating it again would get around the suspension
		_, err := s.runningApp(r, a.ID)
		return nil, err
	}
	ctx := r.Context()
	if err := s.db.Tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE apps SET deleted_at = ? WHERE id = ?", store.Now(), a.ID); err != nil {
			return err
		}
		// the Kaisen build it came from keeps its files, also when the app had moved out
		_, err := tx.ExecContext(ctx, "UPDATE kaisen_builds SET app_id = NULL WHERE app_id = ? AND deleted_at IS NULL", a.ID)
		return err
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.delete", "app", a.ID, "")
	return r.noContent()
}

// --- custom domains ---

func (s *Server) domainsOn() error {
	if !s.cfg.CustomDomains {
		return fail(404, "Custom domains are not enabled on this platform.")
	}
	return nil
}

func (s *Server) setDomain(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var raw string
	if e2 == nil {
		raw, _ = m.Str("host", pyval.Str{Required: true, Min: 1, Max: 255})
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	if err := s.domainsOn(); err != nil {
		return nil, err
	}
	a, err := s.runningApp(r, id)
	if err != nil {
		return nil, err
	}
	host, err := domains.Normalize(s.cfg, raw)
	if err != nil {
		return nil, fail(422, err.Error())
	}
	ctx := r.Context()
	n, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM apps WHERE custom_domain = ? AND id != ? AND deleted_at IS NULL", host, id)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, fail(409, domainTaken)
	}
	token := make([]byte, 16)
	rand.Read(token)
	err = s.changeDomain(ctx, a, func(tx *store.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE apps SET custom_domain = ?, custom_domain_token = ?, custom_domain_status = 'pending', custom_domain_error = NULL, "+
			"custom_domain_verified_at = NULL WHERE id = ?", host, hex.EncodeToString(token), id)
		return err
	})
	if store.IsIntegrity(err) { // someone else was faster, or a deleted app still holds the name
		return nil, fail(409, domainTaken)
	}
	if err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.domain.set", "app", id, "host="+host)
	return s.changedApp(ctx, id)
}

// changeDomain runs fn, and has the reconciler take down the old domain if that one was live.
func (s *Server) changeDomain(ctx context.Context, a *store.App, fn func(*store.Tx) error) error {
	return s.db.Tx(ctx, func(tx *store.Tx) error {
		if err := fn(tx); err != nil || a.DomainStatus.String != "active" {
			return err
		}
		return store.RequeueApp(ctx, tx, a.ID)
	})
}

// domainApp finds the app for the domain routes without a body.
func (s *Server) domainApp(r *request) (*store.App, error) {
	id, err := r.id("app_id")
	if err != nil {
		return nil, err
	}
	if err := s.domainsOn(); err != nil {
		return nil, err
	}
	return s.runningApp(r, id)
}

func (s *Server) verifyDomain(r *request) (*response, error) {
	a, err := s.domainApp(r)
	if err != nil {
		return nil, err
	}
	if a.Domain.String == "" {
		return nil, fail(400, "This app has no custom domain to verify.")
	}
	ctx, host := r.Context(), a.Domain.String
	mode, err := domains.Verify(ctx, s.cfg, s.dns, host, a.DomainToken.String)
	var wrong domains.Error
	if errors.As(err, &wrong) { // kept, so the page shows what is missing until the next try
		if _, err := s.db.ExecContext(ctx, "UPDATE apps SET custom_domain_status = 'pending', custom_domain_error = ? WHERE id = ? AND custom_domain = ? "+
			"AND COALESCE(custom_domain_token, '') = ?", store.Cut(string(wrong), 255), a.ID, host, a.DomainToken.String); err != nil {
			return nil, err
		}
		return s.changedApp(ctx, a.ID)
	}
	if err != nil {
		return nil, err
	}
	// The DNS answers took a while. Only the domain and token they were about become active, and only while the app may run.
	res, err := s.db.ExecContext(ctx, "UPDATE apps SET custom_domain_status = 'active', custom_domain_error = NULL, custom_domain_verified_at = ?, "+store.Requeue+
		" WHERE id = ? AND custom_domain = ? AND custom_domain_token = ? AND status != 'suspended' AND deleted_at IS NULL", store.Now(), a.ID, host, a.DomainToken.String)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, errors.Join(err, fail(409, "The app changed while its domain was being checked. Try again."))
	}
	s.db.Audit(ctx, r.user, "", "app.domain.verify", "app", a.ID, fmt.Sprintf("host=%s mode=%s", host, mode))
	return s.changedApp(ctx, a.ID)
}

func (s *Server) clearDomain(r *request) (*response, error) {
	a, err := s.domainApp(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if a.Domain.String != "" {
		if err := s.changeDomain(ctx, a, func(tx *store.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE apps SET custom_domain = NULL, custom_domain_token = NULL, custom_domain_status = NULL, "+
				"custom_domain_error = NULL, custom_domain_verified_at = NULL WHERE id = ?", a.ID)
			return err
		}); err != nil {
			return nil, err
		}
		s.db.Audit(ctx, r.user, "", "app.domain.clear", "app", a.ID, "host="+a.Domain.String)
	}
	return s.changedApp(ctx, a.ID)
}

// --- templates ---

//go:embed templates.json
var templatesJSON []byte

// templates is the catalog of one-click apps. templates.json is generated from Python's by gen_golden.py.
var templates = func() []pyjson.Obj {
	v, err := pyjson.Unmarshal(templatesJSON)
	if err != nil {
		panic(err)
	}
	var out []pyjson.Obj
	for _, t := range v.([]any) {
		out = append(out, t.(pyjson.Obj))
	}
	return out
}()

func (s *Server) listTemplates(r *request) (*response, error) {
	pg, err := s.db.EngineHasServer(r.Context(), "pg")
	if err != nil {
		return nil, err
	}
	out := slices.Clone(templates)
	for i, t := range out {
		wants, _ := t.Get("wants_db")
		engine, _ := t.Get("db_engine")
		if !pg && wants == true && engine == "pg" {
			out[i] = slices.Clone(t)
			for j := range out[i] {
				if out[i][j].K == "available" {
					out[i][j].V = false
				}
			}
		}
	}
	return &response{status: 200, value: out}, nil
}
