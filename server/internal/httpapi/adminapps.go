package httpapi

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/domains"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Everybody's apps, as administrators see and change them. Port of the apps part of app/routers/admin.py.

func (s *Server) anyApp(ctx context.Context, id int64) (*store.App, error) {
	a, err := store.FindApp(ctx, s.db, "id = ?", id)
	if err == nil && a == nil {
		return nil, fail(404, "We can't find that app. It may have been deleted. Refresh the list.")
	}
	return a, err
}

// onAnyApp is onApp for administrators.
func onAnyApp(fn func(*Server, *request, *store.App) (*response, error)) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		id, err := r.id("app_id")
		if err != nil {
			return nil, err
		}
		a, err := s.anyApp(r.Context(), id)
		if err != nil {
			return nil, err
		}
		return fn(s, r, a)
	}
}

func (s *Server) adminAppsOut(ctx context.Context, apps ...*store.App) ([]pyjson.Obj, error) {
	owners := make([]int64, len(apps))
	for i, a := range apps {
		owners[i] = a.OwnerID
	}
	emails, err := s.emails(ctx, owners)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(apps))
	for i, a := range apps {
		described, _ := s.rules.Describe(ctx, a)
		var engine, via, reason, at any
		if a.WantDB {
			engine = a.Engine
		}
		if a.Status == "suspended" {
			via, reason, at = null(a.SuspendedVia), null(a.SuspendedReason), a.SuspendedAt.JSON()
		}
		out[i] = pyjson.Obj{{K: "id", V: a.ID}, {K: "name", V: a.Name}, {K: "hostname", V: a.Hostname + "." + s.cfg.AppDomain}, {K: "status", V: a.Status},
			{K: "owner_id", V: a.OwnerID}, {K: "owner_email", V: emails[a.OwnerID]}, {K: "image", V: a.Image}, {K: "created_at", V: a.CreatedAt.JSON()},
			{K: "resources", V: described}, {K: "exceeds_platform_caps", V: nil}, {K: "replicas", V: a.Replicas}, {K: "volume", V: volumeOut(a)},
			{K: "want_db", V: a.WantDB}, {K: "want_storage", V: a.WantStorage}, {K: "db_engine", V: engine}, {K: "platform_host", V: s.platformHost(a)},
			{K: "custom_domain", V: null(a.Domain)}, {K: "restarts_app", V: nil}, {K: "suspended_via", V: via}, {K: "suspended_reason", V: reason}, {K: "suspended_at", V: at}}
	}
	return out, nil
}

// changedAnyApp records what was done and answers with the app as it is now.
func (s *Server) changedAnyApp(r *request, id int64, action, detail string) (pyjson.Obj, error) {
	ctx := r.Context()
	s.db.Audit(ctx, r.user, "", action, "app", id, detail)
	a, err := s.anyApp(ctx, id)
	if err != nil {
		return nil, err
	}
	out, err := s.adminAppsOut(ctx, a)
	if err != nil {
		return nil, err
	}
	return out[0], nil
}

func (s *Server) adminListApps(r *request) (*response, error) {
	apps, err := store.Apps(r.Context(), s.db, "TRUE ORDER BY id")
	if err != nil {
		return nil, err
	}
	out, err := s.adminAppsOut(r.Context(), apps...)
	return &response{status: 200, value: out}, err
}

func (s *Server) adminDeleteApp(r *request, a *store.App) (*response, error) {
	ctx := r.Context()
	if _, err := s.db.ExecContext(ctx, "UPDATE apps SET deleted_at = ? WHERE id = ?", store.Now(), a.ID); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.delete", "app", a.ID, "by admin")
	return r.noContent()
}

// appProject returns the project an app is in, deleted or not, or nil for an old app without one.
func (s *Server) appProject(ctx context.Context, a *store.App) (*store.Project, error) {
	if !a.ProjectID.Valid {
		return nil, nil
	}
	ps, err := store.Projects(ctx, s.db, "WHERE p.id = ?", a.ProjectID.Int64)
	if err != nil || len(ps) == 0 {
		return nil, err
	}
	return ps[0], nil
}

// guardAppStop keeps an admin key away from the administrators' own apps and the projects they co-own.
func (s *Server) guardAppStop(r *request, a *store.App) error {
	if !r.viaKey {
		return nil
	}
	ctx := r.Context()
	p, err := s.appProject(ctx, a)
	if err != nil {
		return err
	}
	creator, err := s.db.UserByID(ctx, a.OwnerID)
	if err != nil {
		return err
	}
	target, owned := creator, false
	if p != nil {
		target = nil
		if p.Personal {
			if target, err = s.db.UserByID(ctx, p.CreatedBy); err != nil {
				return err
			}
		}
		if owned, err = s.adminOwned(ctx, p.ID); err != nil {
			return err
		}
	}
	if err := r.guardTarget(target, false); err != nil {
		return err
	}
	if owned || creator != nil && creator.Admin() {
		return fail(409, "This is owned or co-owned by a platform admin, so stopping it needs a web login, not an API key.")
	}
	return s.keyStopGate(r)
}

func (s *Server) suspendApp(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	reason, e2 := r.reason(false)
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	a, err := s.anyApp(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.guardAppStop(r, a); err != nil {
		return nil, err
	}
	by := store.Stop{By: r.user.ID}
	if reason != "" {
		by.Reason = reason
	}
	if err := s.db.Tx(ctx, func(tx *store.Tx) error { return s.db.SuspendApp(ctx, tx, id, by, "admin") }); err != nil {
		return nil, err
	}
	out, err := s.changedAnyApp(r, id, "app.suspend", r.via())
	return &response{status: 200, value: out}, err
}

// heldBy names the wider suspension that still covers an app, or "". An app stopped on its own and then caught in its
// project's or owner's suspension must not start again inside it.
func (s *Server) heldBy(ctx context.Context, a *store.App) (string, error) {
	p, err := s.appProject(ctx, a)
	if err != nil {
		return "", err
	}
	owner := a.OwnerID
	if p != nil {
		switch {
		case p.Status == "suspended" && p.ByUser:
			return "user", nil
		case p.Status == "suspended":
			return "project", nil
		case !p.Personal:
			return "", nil
		}
		owner = p.CreatedBy
	}
	u, err := s.db.UserByID(ctx, owner)
	if err != nil || u == nil || u.Status != "suspended" {
		return "", err
	}
	return "user", nil
}

func (s *Server) unsuspendApp(r *request, a *store.App) (*response, error) {
	if a.Status != "suspended" {
		return nil, fail(409, "This app isn't suspended. Refresh the list.")
	}
	ctx := r.Context()
	held, err := s.heldBy(ctx, a)
	if err != nil {
		return nil, err
	}
	if held != "" {
		return nil, fail(409, fmt.Sprintf("This app is stopped because its %s is suspended. Unsuspend the %s instead.", held, held))
	}
	if err := store.RestoreApp(ctx, s.db, a.ID); err != nil {
		return nil, err
	}
	out, err := s.changedAnyApp(r, a.ID, "app.unsuspend", r.via())
	return &response{status: 200, value: out}, err
}

// --- the fixed subdomain ---

func (s *Server) setPlatformHost(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var raw string
	if e2 == nil {
		raw, _ = m.Str("subdomain", pyval.Str{Required: true, Min: 1, Max: 63})
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if _, err := s.anyApp(ctx, id); err != nil {
		return nil, err
	}
	label, err := domains.Subdomain(s.cfg, raw)
	if err != nil {
		return nil, fail(422, err.Error())
	}
	const taken = "That subdomain is already assigned to another app."
	n, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM apps WHERE platform_subdomain = ? AND id != ? AND deleted_at IS NULL", label, id)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, fail(409, taken)
	}
	// Two apps in different namespaces would claim the same host.
	if n, err = store.Count(ctx, s.db, "SELECT COUNT(*) FROM apps WHERE hostname = ? AND id != ? AND deleted_at IS NULL", label, id); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, fail(409, "That subdomain is already in use as another app's address.")
	}
	err = s.changeLabel(ctx, id, label)
	if store.IsIntegrity(err) { // a deleted app still holds it, or another admin was faster
		return nil, fail(409, taken)
	}
	if err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.platform_host.set", "app", id, "label="+label)
	return s.changedApp(ctx, id)
}

// changeLabel sets the fixed subdomain, or removes it when label is nil, and has the app's addresses rendered again.
func (s *Server) changeLabel(ctx context.Context, id int64, label any) error {
	return s.db.Tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE apps SET platform_subdomain = ? WHERE id = ?", label, id); err != nil {
			return err
		}
		return store.RequeueApp(ctx, tx, id)
	})
}

func (s *Server) clearPlatformHost(r *request, a *store.App) (*response, error) {
	ctx := r.Context()
	if a.Label.String != "" {
		if err := s.changeLabel(ctx, a.ID, nil); err != nil {
			return nil, err
		}
		s.db.Audit(ctx, r.user, "", "app.platform_host.clear", "app", a.ID, "label="+a.Label.String)
	}
	return s.changedApp(ctx, a.ID)
}

// --- replicas and resources ---

func (s *Server) setReplicas(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var n int64
	if e2 == nil {
		n, _ = m.Int("replicas", true, false, 1, s.set.Max("max_replicas"))
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	a, err := s.anyApp(ctx, id)
	if err != nil {
		return nil, err
	}
	if most := s.set.Int(ctx, "max_replicas"); n > int64(most) {
		return nil, fail(422, fmt.Sprintf("Replicas can be at most %d (platform ceiling).", most))
	}
	if a.VolumeGi.Valid && n > 1 {
		return nil, fail(409, "This app has a persistent volume, which can only be attached to one pod, so it can't run more than 1 replica.")
	}
	if err := s.db.SetReplicas(ctx, a, n); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.replicas", "app", id, fmt.Sprintf("%d -> %d", a.Replicas, n))
	return s.changedApp(ctx, id)
}

// resourceFields are the names in the body, in the order Python declares them.
var resourceFields = []string{"cpu_request_m", "cpu_limit_m", "mem_request_mi", "mem_limit_mi", "db_max_connections", "ephemeral_limit_mi", "db_quota_mb",
	"storage_quota_mb", "image_size_mb", "egress_mbit"}

func override(key string) *resources.Override {
	for i := range resources.Overrides {
		if resources.Overrides[i].Key == key {
			return &resources.Overrides[i]
		}
	}
	panic("no such resource: " + key)
}

// change is one field of the body; not valid = null.
type change struct {
	key string
	sql.NullInt64
}

const volumeSize = "volume_size_gi"

func resourceChanges(r *request, set *settings.Settings) ([]change, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	var out []change
	read := func(key string, lo, hi int64) {
		if n, ok := m.Int(key, false, true, lo, hi); m.Has(key) {
			out = append(out, change{key, sql.NullInt64{Int64: n, Valid: ok}})
		}
	}
	for _, key := range resourceFields {
		o := override(key)
		read(key, o.Min, o.Max(set))
	}
	read(volumeSize, config.OverrideVolumeMinGi, set.Max("override_volume_max_gi"))
	return out, m.Done()
}

// underCeilings checks a change against what the settings page allows now.
func (s *Server) underCeilings(ctx context.Context, changes []change) error {
	var bad []string
	for _, c := range changes {
		ceiling := "override_volume_max_gi"
		if c.key != volumeSize {
			ceiling = override(c.key).Ceiling
		}
		if most := s.set.Int(ctx, ceiling); c.Int64 > int64(most) {
			bad = append(bad, fmt.Sprintf("%s can be at most %d %s (platform ceiling).", c.key, most, settings.Unit(ceiling)))
		}
	}
	if bad != nil {
		return fail(422, strings.Join(bad, " "))
	}
	return nil
}

// grownVolume checks a new volume size: a volume that exists can grow, and that is all.
func (s *Server) grownVolume(a *store.App, size sql.NullInt64) error {
	switch {
	case !s.cfg.VolumesEnabled:
		return fail(422, "Persistent volumes aren't enabled on this platform.")
	case !size.Valid:
		return fail(422, "A volume size can't be reset. Volumes only grow.")
	case !a.VolumeGi.Valid:
		return fail(422, "This app has no persistent volume. The owner has to add one first.")
	case size.Int64 < a.VolumeGi.Int64:
		return fail(422, fmt.Sprintf("A volume can't shrink (it is %d GiB). Volumes only grow.", a.VolumeGi.Int64))
	}
	return nil
}

func (s *Server) patchResources(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	changes, e2 := resourceChanges(r, s.set)
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	a, err := s.anyApp(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.underCeilings(ctx, changes); err != nil {
		return nil, err
	}
	next := *a
	var restarts, quota, grown bool
	for _, c := range changes {
		if c.key == volumeSize {
			if err := s.grownVolume(a, c.NullInt64); err != nil {
				return nil, err
			}
			next.VolumeGi, grown = c.NullInt64, c.Int64 != a.VolumeGi.Int64
			continue
		}
		o := override(c.key)
		if v := o.Of(&next); *v != c.NullInt64 {
			*v = c.NullInt64
			restarts = restarts || o.Pod
			quota = quota || c.key == "db_quota_mb" || c.key == "storage_quota_mb"
		}
	}
	// A default request above a lower limit is refused too; Ceilings would quietly lower it.
	most := s.rules.Ceilings(ctx, &next)
	asked := func(v sql.NullInt64, def int64) int64 {
		if v.Valid {
			return v.Int64
		}
		return def
	}
	if asked(next.CPURequestM, config.DefaultCPURequestM) > most.CPULimitM {
		return nil, fail(422, "CPU request can't exceed the CPU limit.")
	}
	if asked(next.MemRequestMi, config.DefaultMemRequestMi) > most.MemLimitMi {
		return nil, fail(422, "Memory request can't exceed the memory limit.")
	}
	if err := s.db.SetOverrides(ctx, &next, restarts || grown); err != nil {
		return nil, err
	}
	detail := resources.OverrideText(a) + " -> " + resources.OverrideText(&next)
	if grown {
		detail += fmt.Sprintf(",volume_size_gi=%d -> %d", a.VolumeGi.Int64, next.VolumeGi.Int64)
	}
	if next.DBConnections != a.DBConnections {
		if err := s.work.SetConnections(ctx, id); err != nil {
			slog.Warn("a new connection limit waits for the next sweep", "app", id, "err", err)
		}
	}
	if quota {
		s.enforce(ctx, id)
	}
	out, err := s.changedAnyApp(r, id, "app.resources", detail)
	if err != nil {
		return nil, err
	}
	_, exceeds := s.rules.Describe(ctx, &next)
	for i := range out {
		switch out[i].K {
		case "exceeds_platform_caps":
			out[i].V = exceeds
		case "restarts_app":
			out[i].V = restarts && a.Status != "suspended"
		}
	}
	return &response{status: 200, value: out}, nil
}
