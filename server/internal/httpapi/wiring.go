package httpapi

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/domains"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/spec"
	"github.com/seaburr/picopaas/server/internal/store"
)

// The diagram of an app and what it is connected to. Port of app/routers/wiring.py. It only uses what the platform has stored,
// so it is quick and works while the cluster or a database server doesn't.

const (
	wiredNames = 20  // names of env vars listed for a database or bucket
	wiredHosts = 200 // hostnames looked up

	staleDaily, staleWeekly = 36 * time.Hour, 8 * 24 * time.Hour
)

var health = map[string]string{"running": "healthy", "error": "unhealthy", "suspended": "suspended", "sleeping": "sleeping"}

// wiring collects the parts of the diagram.
type wiring struct{ nodes, edges []pyjson.Obj }

func (w *wiring) node(id, kind, label, status string, detail pyjson.Obj, link any) {
	w.nodes = append(w.nodes, pyjson.Obj{{K: "id", V: id}, {K: "kind", V: kind}, {K: "label", V: label}, {K: "status", V: status}, {K: "detail", V: detail}, {K: "link", V: link}})
}

// edge points the way that data or traffic takes.
func (w *wiring) edge(from, to, kind, label string) {
	w.edges = append(w.edges, pyjson.Obj{{K: "from", V: from}, {K: "to", V: to}, {K: "kind", V: kind}, {K: "label", V: label}})
}

func linkTo(app int64, page string, anchor any) pyjson.Obj {
	return pyjson.Obj{{K: "page", V: page}, {K: "anchor", V: anchor}, {K: "app_id", V: app}}
}

// plainEnv decrypts the env vars that can be; the rest are left out.
func (s *Server) plainEnv(env []*store.EnvVar) (out []envIn) {
	for _, e := range env {
		if v, err := s.secrets.Decrypt(e.Token); err == nil && utf8.ValidString(v) {
			out = append(out, envIn{e.Key, v, e.Secret})
		}
	}
	return out
}

// using lists the env vars that refer to the app's database or bucket: their names, never a value.
func using(env []envIn, kind string) []string {
	names := []string{}
	for _, e := range env {
		if spec.Uses(e.value, kind) {
			names = append(names, e.key)
		}
	}
	slices.Sort(names)
	return names[:min(wiredNames, len(names))]
}

// neighbor is another app whose address is in an env var.
type neighbor struct {
	*store.App
	key string
}

// neighbors finds the apps that this one's env vars name. Secrets don't count, and apps the caller can't see aren't mentioned.
func (s *Server) neighbors(ctx context.Context, u *store.User, a *store.App, env []envIn) ([]neighbor, error) {
	host := regexp.MustCompile(`(?i)([a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)\.` + regexp.QuoteMeta(strings.ToLower(s.cfg.AppDomain)))
	keys := map[string]string{}
	for _, e := range env {
		if e.secret {
			continue
		}
		for _, m := range host.FindAllStringSubmatch(e.value, -1) {
			if label := strings.ToLower(m[1]); len(keys) < wiredHosts && keys[label] == "" {
				keys[label] = e.key
			}
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	in, labels := store.In(slices.Sorted(maps.Keys(keys)))
	where, args := "id != ? AND (hostname IN "+in+" OR platform_subdomain IN "+in+")", slices.Concat([]any{a.ID}, labels, labels)
	if !u.Admin() {
		where, args = where+" AND "+store.MemberApps, append(args, u.ID, u.ID)
	}
	apps, err := store.Apps(ctx, s.db, where+" ORDER BY id", args...)
	out := make([]neighbor, len(apps))
	for i, o := range apps {
		if out[i] = (neighbor{o, keys[o.Hostname]}); out[i].key == "" {
			out[i].key = keys[o.Label.String]
		}
	}
	return out, err
}

func backupState(b *store.Backups) string {
	limit, since := staleDaily, b.Succeeded
	if b.Schedule == "weekly" {
		limit = staleWeekly
	}
	if !since.Valid {
		since = b.CreatedAt
	}
	failed := func(s sql.NullString) bool { return s.String == "failed" }
	switch {
	case !b.Enabled || b.Locked || b.Schedule == "off":
		return "disabled"
	case failed(b.Status) || failed(b.Database.Status) || failed(b.Bucket.Status) || failed(b.Volume.Status):
		return "failing"
	case time.Since(since.Time) > limit:
		return "stale"
	case !b.Succeeded.Valid:
		return "pending"
	}
	return "ok"
}

func status(over bool) string {
	if over {
		return "over_quota"
	}
	return "ok"
}

func (s *Server) appWiring(r *request, a *store.App) (*response, error) {
	const gib = 1 << 30
	ctx := r.Context()
	loaded, err := store.Deploys(ctx, s.db, []*store.App{a})
	if err != nil {
		return nil, err
	}
	d, env := loaded[0], s.plainEnv(loaded[0].Env)
	saved, err := store.BackupsOf(ctx, s.db, a.ID)
	if err != nil {
		return nil, err
	}
	samples, err := store.Samples(ctx, s.db, a.ID, s.cfg.WiringPoints)
	if err != nil {
		return nil, err
	}
	events, err := store.Events(ctx, s.db, a.ID)
	if err != nil {
		return nil, err
	}
	others, err := s.neighbors(ctx, r.user, a, env)
	if err != nil {
		return nil, err
	}

	limits, me, w := s.rules.Effective(ctx, a), fmt.Sprintf("app:%d", a.ID), &wiring{}
	settings := func(anchor string) pyjson.Obj { return linkTo(a.ID, "settings", anchor) }
	b := saved
	if b == nil {
		b = &store.Backups{Schedule: "daily"}
	}
	// the parts of the app that are backed up: node, name in the backup settings, last one
	type part struct {
		name string
		last store.PartBackup
	}
	var parts []part
	add := func(name string, last store.PartBackup, detail pyjson.Obj) pyjson.Obj {
		parts = append(parts, part{name, last})
		if saved == nil {
			return detail
		}
		return append(detail, pyjson.KV{K: "last_backup_at", V: last.At.JSON()}, pyjson.KV{K: "last_backup_status", V: null(last.Status)})
	}
	used := func(size, most int64, over bool) pyjson.Obj {
		return pyjson.Obj{{K: "used_bytes", V: size}, {K: "cap_bytes", V: most}, {K: "over_quota", V: over}}
	}
	if x := d.Database; x != nil {
		engine := "mysql"
		if a.Engine == "pg" {
			engine = "postgres"
		}
		detail := append(pyjson.Obj{{K: "engine", V: engine}, {K: "db_name", V: x.Name}, {K: "db_user", V: x.User}, {K: "env_vars", V: using(env, "db")}}, used(x.Size, limits.DBQuotaMB<<20, x.Over)...)
		w.node("db", "db", "Database", status(x.Over), add("db", b.Database, detail), settings("database"))
		w.edge(me, "db", "uses", engine)
	}
	if x := d.Bucket; x != nil {
		detail := append(pyjson.Obj{{K: "bucket", V: x.Name}, {K: "region", V: x.Region}, {K: "endpoint", V: x.Endpoint}, {K: "env_vars", V: using(env, "storage")}}, used(x.Size, limits.StorageQuotaMB<<20, x.Over)...)
		w.node("bucket", "bucket", "Object storage", status(x.Over), add("bucket", b.Bucket, detail), settings("storage"))
		w.edge(me, "bucket", "uses", "")
	}
	if size := a.VolumeGi.Int64; size != 0 {
		state, mount := a.VolumePhase.String, a.VolumeMount.String
		if state == "" {
			state = "pending"
		}
		if a.VolumeUsed.Valid && a.VolumeUsed.Int64 >= size*gib {
			state = "over_quota"
		}
		if mount == "" {
			mount = config.VolumeDefaultMount
		}
		detail := pyjson.Obj{{K: "size_gi", V: size}, {K: "mount_path", V: mount}, {K: "phase", V: null(a.VolumePhase)}, {K: "used_bytes", V: number(a.VolumeUsed)},
			{K: "cap_bytes", V: size * gib}, {K: "used_at", V: a.VolumeUsedAt.JSON()}}
		if s.cfg.Work.VolumeBackups {
			detail = add("volume", b.Volume, detail)
		}
		w.node("volume", "volume", "Volume", state, detail, settings("volume"))
		w.edge(me, "volume", "uses", fmt.Sprintf("%d GiB", size))
	}
	if s.cfg.BackupsOn && len(parts) > 0 {
		on, state, most := b.Enabled && !b.Locked, backupState(b), int64(s.set.Int(ctx, "backup_max_bytes_per_app"))
		if saved == nil {
			if on = s.set.Bool(ctx, "backups_enabled_default") && (a.WantDB || a.WantStorage || a.VolumeGi.Int64 != 0); on {
				state = "pending"
			}
		}
		if b.Most.Int64 != 0 {
			most = b.Most.Int64
		}
		kinds := pyjson.Obj{}
		for _, p := range parts {
			kinds = append(kinds, pyjson.KV{K: p.name, V: pyjson.Obj{{K: "last_backup_at", V: p.last.At.JSON()}, {K: "last_status", V: null(p.last.Status)}}})
		}
		w.node("backups", "backups", "Backups", state, pyjson.Obj{{K: "enabled", V: on}, {K: "admin_disabled", V: b.Locked}, {K: "schedule", V: b.Schedule},
			{K: "next_backup_at", V: b.Next.JSON()}, {K: "last_success_at", V: b.Succeeded.JSON()}, {K: "kinds", V: kinds},
			{K: "used_bytes", V: b.Database.Bytes + b.Volume.Bytes + b.Bucket.Bytes}, {K: "cap_bytes", V: most}}, linkTo(a.ID, "backups", nil))
		for _, p := range parts {
			w.edge(p.name, "backups", "backed_up_to", "")
		}
	}

	address := s.domainNodes(w, a, settings("domains"))

	// The Service in front of the pods. How many are ready is known from the newest sample.
	want, ready, state := max(1, a.Replicas), any(nil), "pending"
	if len(samples) > 0 {
		n := max(1, samples[0].Pods)
		if ready, state = n, "scaling"; n >= want {
			state = "serving"
		}
	}
	if a.Status == "suspended" {
		state = "suspended"
	}
	name := manifests.Name(a.ID)
	w.node("service", "service", "Service", state, pyjson.Obj{{K: "name", V: name}, {K: "namespace", V: name}, {K: "dns", V: name + "." + name + ".svc.cluster.local"},
		{K: "type", V: "ClusterIP"}, {K: "port", V: a.Port}, {K: "target_port", V: a.Port}, {K: "balancing", V: "round robin across ready pods"},
		{K: "desired", V: want}, {K: "ready", V: ready}, {K: "ready_source", V: "latest metric sample"}}, nil)
	w.edge("service", me, "routes", "")

	for _, o := range others {
		id := fmt.Sprintf("app:%d", o.ID)
		w.node(id, "app", o.Name, o.Status, pyjson.Obj{{K: "url", V: "https://" + o.Hostname + "." + s.cfg.AppDomain}, {K: "env_var", V: o.key}}, linkTo(o.ID, "health", nil))
		w.edge(me, id, "references", o.key)
	}

	return &response{status: 200, value: pyjson.Obj{{K: "app", V: wiredApp(d, address, limits.CPULimitM, limits.MemLimitMi, samples, events)}, {K: "nodes", V: w.nodes}, {K: "edges", V: w.edges}}}, nil
}

// domainNodes adds the hosts that lead to an app and returns the one to show. A custom domain serves once it is verified.
func (s *Server) domainNodes(w *wiring, a *store.App, link pyjson.Obj) (address string) {
	add := func(host, state, kind string, more ...pyjson.KV) {
		w.node("domain:"+host, "domain", host, state, append(pyjson.Obj{{K: "type", V: kind}, {K: "host", V: host}, {K: "url", V: "https://" + host}}, more...), link)
		w.edge("domain:"+host, "service", "routes", "")
	}
	address = a.Hostname + "." + s.cfg.AppDomain
	add(address, "serving", "default")
	if label := a.Label.String; label != "" {
		address = label + "." + s.cfg.AppDomain
		add(address, "serving", "platform")
	}
	if host := a.Domain.String; host != "" {
		state, ok := map[string]string{"active": "serving", "error": "failed"}[a.DomainStatus.String]
		if !ok {
			state = "pending_dns"
		}
		// the token that proves who owns the domain is only in the settings
		add(host, state, "custom", pyjson.KV{K: "verified_at", V: a.DomainVerified.JSON()}, pyjson.KV{K: "error", V: null(a.DomainError)}, pyjson.KV{K: "cname_host", V: host},
			pyjson.KV{K: "cname_target", V: s.cfg.CNAMETarget}, pyjson.KV{K: "txt_host", V: domains.Challenge(s.cfg, host)})
	}
	return address
}

func wiredApp(d *store.Deploy, address string, cpu, mem int64, samples []*store.Sample, events []*store.Event) pyjson.Obj {
	state := health[d.Status]
	if state == "" {
		state = "starting"
	}
	if d.Sleeping && d.Status != "suspended" {
		state = "sleeping"
	}
	var deployed, cpuNow, memNow, cpuEach, memEach any
	if len(d.Versions) > 0 {
		deployed = d.Versions[0].CreatedAt.JSON()
	}
	pods, series := int64(1), make([]pyjson.Obj, 0, len(samples))
	if len(samples) > 0 {
		x := samples[0]
		pods, cpuNow, memNow = max(1, x.Pods), x.CPUM, x.MemMi
		each := func(n int64) int64 { return int64(math.RoundToEven(float64(n) / float64(pods))) }
		cpuEach, memEach = each(x.CPUM), each(x.MemMi)
	}
	for _, x := range slices.Backward(samples) {
		series = append(series, pyjson.Obj{{K: "ts", V: x.At.JSON()}, {K: "cpu_m", V: x.CPUM}, {K: "memory_mb", V: x.MemMi}, {K: "pods", V: max(1, x.Pods)}})
	}
	restarts := 0
	for _, e := range events {
		if slices.Contains([]string{"oom", "crashed", "evicted", "disk"}, e.Kind) {
			restarts++
		}
	}
	return pyjson.Obj{{K: "id", V: d.ID}, {K: "name", V: d.Name}, {K: "status", V: d.Status}, {K: "health", V: state}, {K: "image", V: d.Image}, {K: "url", V: "https://" + address},
		{K: "replicas", V: max(1, d.Replicas)}, {K: "cpu_m_limit", V: cpu}, {K: "memory_mb_limit", V: mem}, {K: "last_deploy_at", V: deployed},
		{K: "latest_cpu_m", V: cpuNow}, {K: "latest_memory_mb", V: memNow}, {K: "latest_pods", V: pods}, {K: "latest_cpu_m_per_pod", V: cpuEach}, {K: "latest_memory_mb_per_pod", V: memEach},
		{K: "series", V: series}, {K: "restarts", V: restarts}}
}
