package httpapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/seaburr/picopaas/server/internal/backup"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/store"
)

// How the platform is doing. Port of app/health.py, parts of app/admin_diag.py, and backups.overview.

func whatever[T any](v *T) any {
	if v == nil {
		return nil
	}
	return *v
}

// --- the cluster and everything on it ---

// platformFirst are the platform's namespaces that are listed before the others.
var platformFirst = []string{"picopaas-system", "traefik", "cert-manager"}

var appStates = []string{"running", "deploying", "pending", "error", "suspended", "sleeping"}

func (s *Server) health(r *request) (*response, error) {
	ctx := s.set.Hold(r.Context())
	servers, err := s.serverHealth(ctx)
	if err != nil {
		return nil, err
	}
	look := s.work.Cluster(ctx)
	at, errs := any(nil), []string{}
	if look == nil { // the first look isn't there yet
		look = &reconciler.Look{Snapshot: &kube.Snapshot{}}
	} else {
		if at = fmt.Sprint(moment(look.At), "+00:00"); look.Failed != "" {
			errs = append(errs, look.Failed)
		}
		errs = append(errs, look.Errors...)
	}
	pods := map[string][]kube.PodUse{}
	for _, p := range look.Pods {
		pods[p.Namespace] = append(pods[p.Namespace], p)
	}
	apps, err := s.appsHealth(ctx, pods)
	if err != nil {
		return nil, err
	}
	out := pyjson.Obj{{K: "generated_at", V: at}, {K: "warming", V: at == nil}, {K: "metrics_available", V: look.Metrics}, {K: "errors", V: errs},
		{K: "cluster", V: pyjson.Obj{{K: "node_count", V: len(look.Nodes)}, {K: "max_nodes", V: s.cfg.MaxNodes}, {K: "pods_total", V: len(look.Pods)}}},
		{K: "nodes", V: nodesOut(look.Nodes)}, {K: "apps", V: apps}, {K: "platform", V: platformOut(pods)}, {K: "db_servers", V: servers}}
	counts, err := s.counts(ctx)
	if err != nil {
		return nil, err
	}
	backups, err := s.overview(ctx)
	if err != nil {
		return nil, err
	}
	summary := make(pyjson.Obj, 0, 6)
	for _, k := range []string{"enabled", "configured", "counts", "total_repo_bytes", "cap_total_bytes", "warning"} {
		v, _ := backups.Get(k)
		summary = append(summary, pyjson.KV{K: k, V: v})
	}
	open, err := store.OpenAlerts(ctx, s.db)
	return &response{status: 200, value: append(append(out, counts...), pyjson.Obj{{K: "backups", V: summary}, {K: "security_alerts_open", V: open}}...)}, err
}

// serverHealth is the list of database servers, with how each is doing.
func (s *Server) serverHealth(ctx context.Context) ([]pyjson.Obj, error) {
	all, err := store.DBServers(ctx, s.db, "TRUE")
	if err != nil {
		return nil, err
	}
	out, err := s.serversOut(ctx, s.db, all)
	for i, d := range all {
		h := s.work.Server(ctx, d)
		var use, size, up, why any
		if h.Health != nil {
			use = pyjson.Obj{{K: "used", V: h.Connected}, {K: "running", V: h.Running}, {K: "max", V: h.MaxConnections}, {K: "max_used", V: h.MostConnected}}
			size, up = h.DataBytes, h.UptimeSeconds
		} else {
			why = h.Failed
		}
		// Hosts' metrics were only for managed MySQL, whose provider has none: they stay empty.
		out[i] = append(out[i], pyjson.Obj{{K: "connections", V: use}, {K: "data_size_bytes", V: size}, {K: "uptime_seconds", V: up}, {K: "error", V: why},
			{K: "host_metrics", V: nil}, {K: "host_metrics_error", V: nil}, {K: "disk_mb", V: s.cfg.ManagedDBDiskMB}}...)
	}
	return out, err
}

func nodesOut(all []kube.Node) []pyjson.Obj {
	out := make([]pyjson.Obj, len(all))
	for i, n := range all {
		conditions := pyjson.Obj{}
		for _, k := range []string{"DiskPressure", "MemoryPressure", "PIDPressure"} {
			conditions = append(conditions, pyjson.KV{K: k, V: n.Conditions[k]})
		}
		out[i] = pyjson.Obj{{K: "name", V: n.Name}, {K: "ready", V: n.Ready}, {K: "age_s", V: n.AgeS}, {K: "cpu_capacity_m", V: n.CPUCapacityM}, {K: "cpu_allocatable_m", V: n.CPUAllocM},
			{K: "cpu_requested_m", V: n.CPURequestedM}, {K: "cpu_used_m", V: whatever(n.CPUUsedM)}, {K: "mem_capacity_mi", V: n.MemCapacityMi}, {K: "mem_allocatable_mi", V: n.MemAllocMi},
			{K: "mem_requested_mi", V: n.MemRequestedMi}, {K: "mem_used_mi", V: whatever(n.MemUsedMi)}, {K: "pods", V: n.Pods}, {K: "pods_capacity", V: n.PodsCapacity},
			{K: "disk_capacity_mi", V: whatever(n.DiskCapacityMi)}, {K: "disk_allocatable_mi", V: whatever(n.DiskAllocMi)}, {K: "conditions", V: conditions}}
	}
	return out
}

func podOut(p kube.PodUse) pyjson.Obj {
	return pyjson.Obj{{K: "name", V: p.Name}, {K: "ready", V: p.Ready}, {K: "restarts", V: p.Restarts}, {K: "cpu_used_m", V: whatever(p.CPUUsedM)}, {K: "mem_used_mi", V: whatever(p.MemUsedMi)}}
}

func platformOut(pods map[string][]kube.PodUse) []pyjson.Obj {
	names, out := slices.Clone(platformFirst), []pyjson.Obj{}
	var more []string
	for ns := range pods {
		if kube.IsPlatform(ns) && !slices.Contains(platformFirst, ns) {
			more = append(more, ns)
		}
	}
	slices.Sort(more)
	for _, ns := range append(names, more...) {
		for _, p := range pods[ns] {
			out = append(out, slices.Insert(podOut(p), 1, pyjson.KV{K: "namespace", V: ns}))
		}
	}
	return out
}

// sum adds up what is known; nil when nothing is.
func sum(pods []kube.PodUse, of func(kube.PodUse) *int64) any {
	total, known := int64(0), false
	for _, p := range pods {
		if n := of(p); n != nil {
			total, known = total+*n, true
		}
	}
	if !known {
		return nil
	}
	return total
}

func (s *Server) appsHealth(ctx context.Context, pods map[string][]kube.PodUse) ([]pyjson.Obj, error) {
	apps, err := store.Apps(ctx, s.db, "TRUE ORDER BY id")
	if err != nil {
		return nil, err
	}
	owners, err := s.ownersOf(ctx, apps...)
	out := make([]pyjson.Obj, len(apps))
	for i, a := range apps {
		ns := manifests.Name(a.ID)
		mine, limits, replicas := slices.Clone(pods[ns]), s.rules.Effective(ctx, a), max(1, a.Replicas)
		if a.Sleeping { // it is meant to have no pods
			replicas = 0
		}
		slices.SortStableFunc(mine, func(a, b kube.PodUse) int { return cmp.Compare(a.Name, b.Name) })
		ready, restarts, each := 0, int64(0), make([]pyjson.Obj, len(mine))
		for j, p := range mine {
			if each[j], restarts = podOut(p), restarts+p.Restarts; p.Ready {
				ready++
			}
		}
		slots := max(replicas, int64(len(mine))) // while a new version starts, there is a pod more
		out[i] = pyjson.Obj{{K: "id", V: a.ID}, {K: "name", V: a.Name}, {K: "owner_email", V: owners[a.ID]}, {K: "status", V: a.Status}, {K: "namespace", V: ns}, {K: "pods_ready", V: ready},
			{K: "pods_total", V: len(mine)}, {K: "restarts", V: restarts}, {K: "cpu_used_m", V: sum(mine, func(p kube.PodUse) *int64 { return p.CPUUsedM })},
			{K: "mem_used_mi", V: sum(mine, func(p kube.PodUse) *int64 { return p.MemUsedMi })}, {K: "cpu_limit_m", V: limits.CPULimitM}, {K: "mem_limit_mi", V: limits.MemLimitMi},
			{K: "replicas", V: replicas}, {K: "cpu_capacity_m", V: slots * limits.CPULimitM}, {K: "mem_capacity_mi", V: slots * limits.MemLimitMi}, {K: "pod_usage", V: each}}
	}
	return out, err
}

// counts are numbers from the database alone, so an approval shows up right away.
func (s *Server) counts(ctx context.Context) (pyjson.Obj, error) {
	type count struct {
		of string
		n  int
	}
	by := func(all []*count, names ...string) (out pyjson.Obj, total int) {
		out = make(pyjson.Obj, len(names))
		for i, name := range names {
			out[i] = pyjson.KV{K: name, V: 0}
		}
		for _, c := range all {
			if total += c.n; slices.Contains(names, c.of) {
				set(out, c.of, c.n)
			}
		}
		return out, total
	}
	fields := func(c *count) []any { return []any{&c.of, &c.n} }
	const present, live, flag = "status NOT IN ('deleted', 'rejected')", "deleted_at IS NULL", "COALESCE(SUM(CASE WHEN "
	users, err := store.List(ctx, s.db, fields, "SELECT status, COUNT(*) FROM users WHERE "+present+" GROUP BY status")
	if err != nil {
		return nil, err
	}
	apps, err := store.List(ctx, s.db, fields, "SELECT status, COUNT(*) FROM apps WHERE "+live+" GROUP BY status")
	if err != nil {
		return nil, err
	}
	admins, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM users WHERE role = 'platform_admin' AND "+present)
	if err != nil {
		return nil, err
	}
	var ever, built, runs, databases, buckets, volumes, mysql, postgres int64
	if err := s.db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM apps), (SELECT COUNT(DISTINCT build_id) FROM kaisen_runs WHERE status = 'done'), (SELECT COUNT(*) FROM kaisen_runs)").
		Scan(&ever, &built, &runs); err != nil {
		return nil, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT "+flag+"want_db THEN 1 ELSE 0 END), 0), "+flag+"want_storage THEN 1 ELSE 0 END), 0), "+flag+"volume_size_gi IS NOT NULL THEN 1 ELSE 0 END), 0), "+
		flag+"want_db AND db_engine = 'mysql' THEN 1 ELSE 0 END), 0), "+flag+"want_db AND db_engine = 'pg' THEN 1 ELSE 0 END), 0) FROM apps WHERE "+live).
		Scan(&databases, &buckets, &volumes, &mysql, &postgres); err != nil {
		return nil, err
	}
	type person struct {
		idText
		since store.Time
	}
	waiting, err := store.List(ctx, s.db, func(p *person) []any { return []any{&p.id, &p.text, &p.since} },
		"SELECT id, email, created_at FROM users WHERE role = 'user' AND status = 'pending' ORDER BY created_at, id LIMIT 20")
	pending := make([]pyjson.Obj, len(waiting))
	for i, p := range waiting {
		pending[i] = pyjson.Obj{{K: "id", V: p.id}, {K: "email", V: p.text}, {K: "created_at", V: p.since.JSON()}}
	}
	people, all := by(users, "active", "pending", "suspended")
	states, total := by(apps, appStates...)
	return pyjson.Obj{{K: "statistics", V: pyjson.Obj{{K: "apps_ever_deployed", V: ever}, {K: "kaisen_apps_ever_built", V: built}, {K: "kaisen_runs_ever", V: runs}}},
		{K: "users", V: append(append(pyjson.Obj{{K: "total", V: all}}, people...), pyjson.KV{K: "admins", V: admins})}, {K: "pending_users", V: pending},
		{K: "workloads", V: pyjson.Obj{{K: "apps_total", V: total}, {K: "by_status", V: states}, {K: "with_db", V: databases}, {K: "with_storage", V: buckets}, {K: "with_volume", V: volumes},
			{K: "by_db_engine", V: pyjson.Obj{{K: "mysql", V: mysql}, {K: "postgres", V: postgres}}}}}}, err
}

// --- backups ---

// withBackups are the backup settings of all apps, deleted ones too, with their apps and whom to tell.
func (s *Server) withBackups(ctx context.Context) (all []*store.Backups, apps map[int64]*store.App, err error) {
	if all, err = store.BackupsWhere(ctx, s.db, "TRUE ORDER BY c.app_id"); err != nil {
		return nil, nil, err
	}
	list, err := store.AnyApps(ctx, s.db, "id IN (SELECT app_id FROM app_backup_config)")
	apps = make(map[int64]*store.App, len(list))
	for _, a := range list {
		apps[a.ID] = a
	}
	all = slices.DeleteFunc(all, func(b *store.Backups) bool { return apps[b.AppID] == nil }) // new since a moment ago
	return all, apps, err
}

// overview is how the backups of all apps are doing.
func (s *Server) overview(ctx context.Context) (pyjson.Obj, error) {
	e, now, most := s.backups, time.Now(), s.backups.Total(ctx)
	counts := pyjson.Obj{}
	for _, k := range []string{"ok", "pending", "stale", "failing", "disabled"} {
		counts = append(counts, pyjson.KV{K: k, V: 0})
	}
	n, total, apps, kept, warning := map[string]int{}, int64(0), []pyjson.Obj{}, []pyjson.Obj{}, any(nil)
	if s.cfg.BackupsOn {
		all, of, err := s.withBackups(ctx)
		if err != nil {
			return nil, err
		}
		list := make([]*store.App, len(all))
		for i, b := range all {
			list[i] = of[b.AppID]
		}
		owners, err := s.ownersOf(ctx, list...)
		if err != nil {
			return nil, err
		}
		for i, b := range all {
			a := list[i]
			total += b.Size()
			if a.DeletedAt.Valid {
				kept = append(kept, pyjson.Obj{{K: "app_id", V: a.ID}, {K: "name", V: a.Name}, {K: "owner_email", V: owners[a.ID]}, {K: "repo_bytes", V: b.Size()},
					{K: "retained_until", V: b.KeptUntil.JSON()}, {K: "purged_at", V: b.Purged.JSON()}})
				continue
			}
			state := backup.State(b, now)
			n[state]++
			set(counts, state, n[state])
			apps = append(apps, pyjson.Obj{{K: "app_id", V: a.ID}, {K: "name", V: a.Name}, {K: "owner_email", V: owners[a.ID]}, {K: "state", V: state}, {K: "enabled", V: b.Enabled},
				{K: "schedule", V: b.Schedule}, {K: "admin_disabled", V: b.Locked}, {K: "cap_bytes", V: e.Most(ctx, b)}, {K: "last_success_at", V: b.Succeeded.JSON()},
				{K: "last_status", V: nullable(b.Status)}, {K: "last_error", V: nullable(b.Error)}, {K: "next_backup_at", V: b.Next.JSON()}, {K: "repo_bytes", V: b.Size()}})
		}
		if !s.cfg.Work.BackupStore {
			warning = "Backups are on but the backup bucket or key is not configured; nothing is being backed up."
		} else if float64(total) >= 0.8*float64(most) {
			warning = nearlyFull
		}
	}
	return pyjson.Obj{{K: "enabled", V: s.cfg.BackupsOn}, {K: "configured", V: s.cfg.Work.BackupStore}, {K: "cap_per_app_bytes", V: e.Most(ctx, nil)}, {K: "cap_total_bytes", V: most},
		{K: "total_repo_bytes", V: total}, {K: "warning", V: warning}, {K: "counts", V: counts}, {K: "apps", V: apps}, {K: "retained", V: kept}}, nil
}

func (s *Server) backupsOverview(r *request) (*response, error) {
	out, err := s.overview(s.set.Hold(r.Context()))
	return &response{status: 200, value: out}, err
}

const (
	nearlyFull = "Backup storage is above 80% of the platform cap."
	backupFull = "Backup storage is AT the platform cap: new scheduled backups are being skipped until space is freed."
	sizesNote  = "Sizes are the restic repository sizes each app's last backup recorded (already deduplicated). They exclude short-lived download exports and any object-store overhead, " +
		"so the bucket itself can be a bit larger."

	biggestShown  = 10
	failuresShown = 100
)

func (s *Server) backupHealth(r *request) (*response, error) {
	m := pyval.Query(r.URL.RawQuery)
	days, sent := m.Int("days", false, false, 1, 30)
	if err := m.Done(); err != nil {
		return nil, err
	}
	if !sent {
		days = 7
	}
	ctx, now := s.set.Hold(r.Context()), store.Now()
	storage, err := s.backupStorage(ctx)
	if err != nil {
		return nil, err
	}
	failed, stuck, err := s.backupTroubles(ctx, now, int(days))
	if err != nil {
		return nil, err
	}
	swept, err := s.backups.LastSweep(ctx)
	if err != nil {
		return nil, err
	}
	platform, err := s.platformBackups(ctx, r.user.ID, now.Time)
	return &response{status: 200, value: pyjson.Obj{{K: "enabled", V: s.cfg.BackupsOn}, {K: "configured", V: s.cfg.Work.BackupStore}, {K: "storage", V: storage}, {K: "days", V: days},
		{K: "failures", V: failed}, {K: "stuck", V: stuck}, {K: "sweeper", V: swept}, {K: "platform_db", V: platform}}}, err
}

// backupStorage is what the backups take, and which apps' take the most.
func (s *Server) backupStorage(ctx context.Context) (pyjson.Obj, error) {
	all, of, err := s.withBackups(ctx)
	if err != nil {
		return nil, err
	}
	var creators []int64
	for _, a := range of {
		creators = append(creators, a.OwnerID)
	}
	emails, err := s.emails(ctx, creators)
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(b *store.Backups) bool { return of[b.AppID].DeletedAt.Valid && (b.Purged.Valid || b.Size() <= 0) })
	slices.SortStableFunc(all, func(a, b *store.Backups) int {
		return cmp.Or(cmp.Compare(b.Size(), a.Size()), cmp.Compare(a.AppID, b.AppID))
	})
	apps, deleted, used, some := make([]pyjson.Obj, len(all)), []pyjson.Obj{}, int64(0), 0
	for i, b := range all {
		a, until := of[b.AppID], any(nil)
		if a.DeletedAt.Valid {
			until = b.KeptUntil.JSON()
		}
		most := s.backups.Most(ctx, b)
		apps[i] = pyjson.Obj{{K: "app_id", V: a.ID}, {K: "name", V: a.Name}, {K: "owner_email", V: emails[a.OwnerID]}, {K: "deleted", V: a.DeletedAt.Valid}, {K: "purge_after", V: until},
			{K: "repo_bytes", V: b.Size()}, {K: "db_bytes", V: b.Database.Bytes}, {K: "volume_bytes", V: b.Volume.Bytes}, {K: "bucket_bytes", V: b.Bucket.Bytes}, {K: "cap_bytes", V: most},
			{K: "full", V: b.Size() >= most}, {K: "admin_disabled", V: b.Locked}}
		if a.DeletedAt.Valid {
			deleted = append(deleted, apps[i])
		}
		if used += b.Size(); b.Size() > 0 {
			some++
		}
	}
	most, percent, warning := s.backups.Total(ctx), any(nil), any(nil)
	if most > 0 {
		percent = round1(100 * float64(used) / float64(most))
		switch {
		case used >= most:
			warning = backupFull
		case float64(used) >= 0.8*float64(most):
			warning = nearlyFull
		}
	}
	return pyjson.Obj{{K: "used_bytes", V: used}, {K: "cap_bytes", V: most}, {K: "used_pct", V: percent}, {K: "apps_with_backups", V: some}, {K: "top_apps", V: apps[:min(len(apps), biggestShown)]},
		{K: "deleted_apps", V: deleted}, {K: "over_cap", V: most > 0 && used >= most}, {K: "warning", V: warning}, {K: "note", V: sizesNote}}, nil
}

// backupTroubles are the backups that failed in the last days, and the runs that take too long.
func (s *Server) backupTroubles(ctx context.Context, now store.Time, days int) (failed, stuck []pyjson.Obj, err error) {
	bad, err1 := store.BackupRuns(ctx, s.db, "status = 'failed' AND kind IN ('db', 'bucket', 'volume') AND created_at >= ? AND app_id IN (SELECT id FROM apps WHERE deleted_at IS NULL) "+
		"ORDER BY id DESC LIMIT ?", now.Ago(time.Duration(days)*24*time.Hour), failuresShown)
	going, err2 := store.BackupRuns(ctx, s.db, "status IN ('queued', 'running') ORDER BY id")
	if err := errors.Join(err1, err2); err != nil {
		return nil, nil, err
	}
	var ids, creators []int64
	for _, x := range append(slices.Clone(bad), going...) {
		ids = append(ids, x.AppID)
	}
	in, args := store.In(ids)
	apps, err := store.AnyApps(ctx, s.db, "id IN "+in, args...)
	if err != nil {
		return nil, nil, err
	}
	of := map[int64]*store.App{}
	for _, a := range apps {
		of[a.ID], creators = a, append(creators, a.OwnerID)
	}
	emails, err := s.emails(ctx, creators)
	if err != nil {
		return nil, nil, err
	}
	type good struct {
		app, last int64
		kind      string
	}
	fine, err := store.List(ctx, s.db, func(g *good) []any { return []any{&g.app, &g.kind, &g.last} }, "SELECT app_id, kind, MAX(id) FROM backup_runs WHERE status = 'succeeded' "+
		"AND `trigger` IN ('scheduled', 'manual', 'final') AND app_id IN "+in+" GROUP BY app_id, kind", args...)
	show := func(x *store.BackupRun, more pyjson.KV) pyjson.Obj {
		a, at := of[x.AppID], x.Finished
		if !at.Valid {
			at = x.StartedAt
		}
		if !at.Valid {
			at = x.CreatedAt
		}
		return pyjson.Obj{{K: "run_id", V: x.ID}, {K: "app_id", V: x.AppID}, {K: "app_name", V: a.Name}, {K: "app_deleted", V: a.DeletedAt.Valid}, {K: "owner_email", V: emails[a.OwnerID]},
			{K: "kind", V: x.Kind}, {K: "trigger", V: x.Trigger}, {K: "status", V: x.Status}, {K: "error", V: nullable(x.Error)}, {K: "at", V: at.JSON()}, more}
	}
	failed, stuck = []pyjson.Obj{}, []pyjson.Obj{}
	for _, x := range bad {
		still := !slices.ContainsFunc(fine, func(g *good) bool { return g.app == x.AppID && g.kind == x.Kind && g.last > x.ID })
		failed = append(failed, show(x, pyjson.KV{K: "still_failing", V: still}))
	}
	patience := s.cfg.Work.Backup.Deadline + 2*time.Minute
	for _, x := range going {
		since, most := x.CreatedAt, 2*patience // a queued one also waits for the others
		if x.Status == "running" {
			if most = patience; x.StartedAt.Valid {
				since = x.StartedAt
			}
		}
		if age := now.Sub(since.Time); age > most {
			stuck = append(stuck, show(x, pyjson.KV{K: "age_seconds", V: int64(age / time.Second)}))
		}
	}
	return failed, stuck, err
}

// platformBackups are the last backups of the platform's own database. Of the downloads, an administrator sees only their own.
func (s *Server) platformBackups(ctx context.Context, admin int64, now time.Time) (pyjson.Obj, error) {
	const isBackup = "`trigger` NOT IN ('export', 'prune')"
	runs, err := store.PlatformBackups(ctx, s.db, isBackup+" ORDER BY id DESC LIMIT 10")
	if err != nil {
		return nil, err
	}
	good, err := store.OnePlatformBackup(ctx, s.db, isBackup+" AND status = 'succeeded' ORDER BY id DESC")
	if err != nil {
		return nil, err
	}
	exports, err := store.PlatformBackups(ctx, s.db, "`trigger` = 'export' AND requested_by = ? ORDER BY id DESC", admin)
	if err != nil {
		return nil, err
	}
	live, failed, decided := map[string]*store.PlatformBackup{}, any(nil), false
	for _, x := range exports {
		at, state := x.Finished, backup.PlatformExportState(x, now)
		if !at.Valid {
			at = x.CreatedAt
		}
		if state == "failed" && !decided && now.Sub(at.Time) < time.Hour {
			failed = pyjson.Obj{{K: "id", V: x.ID}, {K: "snapshot_id", V: nullable(x.Snapshot)}, {K: "error", V: nullable(x.Error)}, {K: "failed_at", V: at.JSON()}}
		}
		decided = decided || state != "expired" // only the newest of the others counts
		if snapshot := x.Snapshot.String; state != "failed" && state != "expired" && snapshot != "" && live[snapshot] == nil {
			live[snapshot] = x
		}
	}
	o, on := &s.cfg.Work.Backup, s.backups.PlatformOn()
	var last, size any
	stale := true
	if good != nil {
		at := good.Finished
		if last, size = at.JSON(), number(good.Repo); !at.Valid {
			at = good.CreatedAt
		}
		stale = now.Sub(at.Time) > o.PlatformEvery*3/2+time.Hour
	}
	out := make([]pyjson.Obj, len(runs))
	for i, x := range runs {
		var export any
		done := x.Status == "succeeded"
		if e := live[x.Snapshot.String]; done && e != nil {
			state, until := backup.PlatformExportState(e, now), any(nil)
			if state == "ready" {
				until = moment(backup.PlatformExportUntil(e))
			}
			export = pyjson.Obj{{K: "id", V: e.ID}, {K: "status", V: state}, {K: "available_until", V: until}}
		}
		out[i] = pyjson.Obj{{K: "id", V: x.ID}, {K: "trigger", V: x.Trigger}, {K: "status", V: x.Status}, {K: "error", V: nullable(x.Error)}, {K: "created_at", V: x.CreatedAt.JSON()},
			{K: "finished_at", V: x.Finished.JSON()}, {K: "bytes_added", V: number(x.Added)}, {K: "repo_bytes", V: number(x.Repo)}, {K: "snapshot_id", V: nullable(x.Snapshot)},
			{K: "downloadable", V: on && o.ExportsSafe() && done && x.Snapshot.String != ""}, {K: "export", V: export}}
	}
	return pyjson.Obj{{K: "enabled", V: o.Platform}, {K: "active", V: on}, {K: "interval_hours", V: int64(o.PlatformEvery / time.Hour)},
		{K: "keep", V: pyjson.Obj{{K: "daily", V: o.KeepPlatform.Daily}, {K: "weekly", V: o.KeepPlatform.Weekly}, {K: "monthly", V: o.KeepPlatform.Monthly}}}, {K: "last_success_at", V: last},
		{K: "repo_bytes", V: size}, {K: "stale", V: on && stale}, {K: "download_per_hour", V: s.set.Int(ctx, "backup_export_max_per_hour")}, {K: "failed_download", V: failed},
		{K: "runs", V: out}}, nil
}
