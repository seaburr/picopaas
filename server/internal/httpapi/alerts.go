package httpapi

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/seaburr/picopaas/server/internal/alerts"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Security alerts, and the ones about apps on a page of their own. Port of app/routers/admin_security.py and admin_abuse.py.
// Nothing here stops anything: administrators do that with the routes for apps and users.

const (
	alertsShown    = 200
	appAlertsShown = 50 // of one app
	appsShown      = 200
	pointsShown    = 1500
	cpuHours       = 3
	trafficHours   = 24
)

var (
	abuseKinds = []string{"image_denylist", "cpu_pinned", "proxy_traffic", "high_throughput", "outbound_host_scan", "outbound_port_scan", "outbound_brute_force",
		"outbound_blocked_ports"}
	severities = []string{"high", "medium", "low"}
)

// rank is 3 for a high severity and 0 for none.
func rank(severity string) int {
	i := slices.Index(severities, severity)
	if i < 0 {
		return 0
	}
	return len(severities) - i
}

func nullable(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}

// evidence is what an alert counted; none is what to return when there is nothing.
func evidence(a *store.SecurityAlert, none any) any {
	v, err := pyjson.Unmarshal([]byte(a.Evidence.String))
	if o, ok := v.(pyjson.Obj); err == nil && ok {
		return o
	}
	return none
}

func alertOut(a *store.SecurityAlert) pyjson.Obj {
	return pyjson.Obj{{K: "id", V: a.ID}, {K: "kind", V: a.Kind}, {K: "severity", V: a.Severity}, {K: "subject_type", V: nullable(a.SubjectType)},
		{K: "subject_id", V: nullable(a.SubjectID)}, {K: "message", V: a.Message}, {K: "evidence", V: evidence(a, nil)}, {K: "first_seen", V: a.First.JSON()},
		{K: "last_seen", V: a.Last.JSON()}, {K: "count", V: a.Count}, {K: "acknowledged_at", V: a.Acked.JSON()}, {K: "acknowledged_by", V: number(a.AckedBy)}}
}

func (s *Server) countAlerts(r *request) (*response, error) {
	n, err := store.OpenAlerts(r.Context(), s.db)
	return &response{status: 200, value: pyjson.Obj{{K: "open", V: n}}}, err
}

// everyAlert reads the status parameter: open ones, or all.
func everyAlert(r *request) (bool, error) {
	m := pyval.Query(r.URL.RawQuery)
	status, _ := m.OneOf("status", false, false, "open", "all")
	return status == "all", m.Done()
}

func (s *Server) listAlerts(r *request) (*response, error) {
	all, err := everyAlert(r)
	if err != nil {
		return nil, err
	}
	rows, err := store.Alerts(r.Context(), s.db, "(? OR acknowledged_at IS NULL) ORDER BY last_seen DESC, id DESC LIMIT ?", all, alertsShown)
	out := make([]pyjson.Obj, len(rows))
	for i, a := range rows {
		out[i] = alertOut(a)
	}
	return &response{status: 200, value: out}, err
}

func (s *Server) ackAlert(r *request) (*response, error) {
	id, err := r.id("alert_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	find := func() (*store.SecurityAlert, error) {
		rows, err := store.Alerts(ctx, s.db, "id = ?", id)
		if err == nil && len(rows) == 0 {
			err = fail(404, "Alert not found.")
		}
		if err != nil {
			return nil, err
		}
		return rows[0], nil
	}
	a, err := find()
	if err != nil {
		return nil, err
	}
	if !a.Acked.Valid {
		done, err := store.AckAlert(ctx, s.db, a, r.user.ID)
		if err != nil {
			return nil, err
		}
		if done {
			s.db.Audit(ctx, r.user, "", "security_alert.acknowledge", "security_alert", a.ID, "kind="+a.Kind)
		}
		if a, err = find(); err != nil {
			return nil, err
		}
	}
	return &response{status: 200, value: alertOut(a)}, nil
}

func (s *Server) abuseSummary(r *request) (*response, error) {
	ctx := r.Context()
	in, args := store.In(abuseKinds)
	type count struct {
		kind, severity string
		n              int
	}
	rows, err := store.List(ctx, s.db, func(c *count) []any { return []any{&c.kind, &c.severity, &c.n} },
		"SELECT kind, severity, COUNT(*) FROM security_alerts WHERE subject_type = 'app' AND acknowledged_at IS NULL AND kind IN "+in+" GROUP BY kind, severity", args...)
	if err != nil {
		return nil, err
	}
	counts := map[[2]string]int{} // kind, severity; "" = all
	for _, c := range rows {
		for _, k := range [][2]string{{c.kind, c.severity}, {c.kind, ""}, {"", c.severity}, {"", ""}} {
			counts[k] += c.n
		}
	}
	of := func(kind string) (out pyjson.Obj) {
		for _, sev := range severities {
			out = append(out, pyjson.KV{K: sev, V: counts[[2]string{kind, sev}]})
		}
		return out
	}
	var kinds pyjson.Obj
	for _, k := range abuseKinds {
		kinds = append(kinds, pyjson.KV{K: k, V: append(of(k), pyjson.KV{K: "total", V: counts[[2]string{k, ""}]})})
	}
	flagged := func(d time.Duration) (n int) {
		if err == nil {
			n, err = store.Count(ctx, s.db, "SELECT COUNT(DISTINCT subject_id) FROM security_alerts WHERE subject_type = 'app' AND last_seen >= ? AND kind IN "+in,
				append([]any{store.Now().Ago(d)}, args...)...)
		}
		return n
	}
	day, week, f := flagged(24*time.Hour), flagged(7*24*time.Hour), s.work.FlowStatus()
	return &response{status: 200, value: pyjson.Obj{{K: "open", V: counts[[2]string{}]}, {K: "by_kind", V: kinds}, {K: "by_severity", V: of("")},
		{K: "apps_flagged_24h", V: day}, {K: "apps_flagged_7d", V: week}, {K: "flow_stream", V: pyjson.Obj{{K: "enabled", V: f.On}, {K: "running", V: f.Running},
			{K: "up", V: f.Up}, {K: "last_flow_at", V: f.Last.JSON()}, {K: "flows_seen", V: f.Flows}, {K: "namespaces", V: f.Apps}}}}}, err
}

// accused is an app with whose it is.
type accused struct {
	*store.App
	owner   *store.User
	project any // its name
}

func (s *Server) accused(ctx context.Context, ids []int64) ([]accused, error) {
	in, args := store.In(ids)
	apps, err := store.AnyApps(ctx, s.db, "id IN "+in+" ORDER BY id", args...)
	if err != nil || len(apps) == 0 {
		return nil, err
	}
	var owners, projects []int64
	for _, a := range apps {
		owners, projects = append(owners, a.OwnerID), append(projects, a.ProjectID.Int64)
	}
	in, args = store.In(owners)
	users, err := s.db.Users(ctx, "id IN "+in, args...)
	if err != nil {
		return nil, err
	}
	in, args = store.In(projects)
	names, err := store.List(ctx, s.db, (*idText).fields, "SELECT id, name FROM projects WHERE id IN "+in, args...)
	var out []accused
	for _, a := range apps {
		x := accused{App: a}
		if i := slices.IndexFunc(users, func(u *store.User) bool { return u.ID == a.OwnerID }); i >= 0 {
			x.owner = users[i]
		} else {
			continue
		}
		if i := slices.IndexFunc(names, func(p *idText) bool { return a.ProjectID.Valid && p.id == a.ProjectID.Int64 }); i >= 0 {
			x.project = names[i].text
		}
		out = append(out, x)
	}
	return out, err
}

func abuseOut(alerts []*store.SecurityAlert) []pyjson.Obj {
	out := make([]pyjson.Obj, len(alerts))
	for i, a := range alerts {
		o := alertOut(a)
		o[6].V = evidence(a, pyjson.Obj{})
		out[i] = slices.Concat(o[:3], o[5:]) // without its subject, which is the app
	}
	return out
}

func (s *Server) abuseApps(r *request) (*response, error) {
	all, err := everyAlert(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	in, args := store.In(abuseKinds)
	rows, err := store.Alerts(ctx, s.db, "(? OR acknowledged_at IS NULL) AND subject_type = 'app' AND kind IN "+in+" ORDER BY last_seen DESC, id DESC LIMIT ?",
		slices.Concat([]any{all}, args, []any{alertsShown * 5})...)
	if err != nil {
		return nil, err
	}
	of, ids := map[int64][]*store.SecurityAlert{}, []int64{}
	for _, a := range rows {
		id, err := strconv.ParseInt(a.SubjectID.String, 10, 32)
		if err != nil {
			continue
		}
		if of[id] == nil {
			ids = append(ids, id)
		}
		of[id] = append(of[id], a)
	}
	apps, err := s.accused(ctx, ids)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(apps, func(a, b accused) int { return of[b.ID][0].Last.Compare(of[a.ID][0].Last.Time) }) // they are in order
	out := []pyjson.Obj{}
	for _, a := range apps[:min(len(apps), appsShown)] {
		type kind struct{ name, severity string }
		var kinds []kind
		alerts, open, first := of[a.ID], 0, of[a.ID][0].First
		for _, x := range alerts {
			if x.First.Before(first.Time) {
				first = x.First
			}
			if x.Acked.Valid {
				continue
			}
			open++
			if i := slices.IndexFunc(kinds, func(k kind) bool { return k.name == x.Kind }); i < 0 {
				kinds = append(kinds, kind{x.Kind, x.Severity})
			} else if rank(x.Severity) > rank(kinds[i].severity) {
				kinds[i].severity = x.Severity
			}
		}
		slices.SortStableFunc(kinds, func(a, b kind) int { return rank(b.severity) - rank(a.severity) })
		worst, list := any(nil), []pyjson.Obj{}
		for i, k := range kinds {
			if i == 0 {
				worst = k.severity
			}
			list = append(list, pyjson.Obj{{K: "kind", V: k.name}, {K: "severity", V: k.severity}})
		}
		out = append(out, pyjson.Obj{{K: "app_id", V: a.ID}, {K: "name", V: a.Name}, {K: "hostname", V: a.Hostname + "." + s.cfg.AppDomain}, {K: "image", V: a.Image},
			{K: "owner_id", V: a.owner.ID}, {K: "owner_email", V: a.owner.Email}, {K: "owner_status", V: a.owner.Status}, {K: "project_id", V: number(a.ProjectID)},
			{K: "project", V: a.project}, {K: "status", V: a.Status}, {K: "deleted", V: a.DeletedAt.Valid}, {K: "open_kinds", V: list}, {K: "max_severity", V: worst},
			{K: "open_alerts", V: open}, {K: "first_seen", V: first.JSON()}, {K: "last_seen", V: alerts[0].Last.JSON()},
			{K: "alerts", V: abuseOut(alerts[:min(len(alerts), 10)])}})
	}
	return &response{status: 200, value: out}, nil
}

func (s *Server) abuseApp(r *request) (*response, error) {
	id, err := r.id("app_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	found, err := s.accused(ctx, []int64{id})
	if err == nil && len(found) == 0 {
		err = fail(404, "App not found.")
	}
	if err != nil {
		return nil, err
	}
	a, now := found[0], store.Now()
	in, args := store.In(abuseKinds)
	about, err := store.Alerts(ctx, s.db, "subject_type = 'app' AND subject_id = ? AND kind IN "+in+" ORDER BY last_seen DESC, id DESC LIMIT ?",
		slices.Concat([]any{fmt.Sprint(id)}, args, []any{appAlertsShown})...)
	if err != nil {
		return nil, err
	}
	limit, cpu, traffic, deleted := s.rules.Effective(ctx, a.App).CPULimitM, []pyjson.Obj{}, []pyjson.Obj{}, a.DeletedAt.Valid
	if !deleted {
		samples, err := store.SamplesSince(ctx, s.db, id, now.Ago(cpuHours*time.Hour), pointsShown)
		if err != nil {
			return nil, err
		}
		for _, x := range samples {
			cpu = append(cpu, pyjson.Obj{{K: "ts", V: x.At.JSON()}, {K: "cpu_m", V: x.CPUM}, {K: "pods", V: x.Pods}, {K: "limit_m", V: limit * max(x.Pods, 1)}})
		}
		counters, err := store.AppTraffic(ctx, s.db, id, now.Ago(trafficHours*time.Hour), pointsShown)
		if err != nil {
			return nil, err
		}
		for _, x := range alerts.Between(counters) {
			traffic = append(traffic, pyjson.Obj{{K: "ts", V: x.At.JSON()}, {K: "rx_bytes", V: x.RX}, {K: "tx_bytes", V: x.TX}})
		}
	}
	match := any(nil)
	if t := alerts.Tool(a.Image); t != "" {
		match = t
	}
	return &response{status: 200, value: pyjson.Obj{{K: "app_id", V: a.ID}, {K: "name", V: a.Name}, {K: "hostname", V: a.Hostname + "." + s.cfg.AppDomain}, {K: "image", V: a.Image},
		{K: "denylist_match", V: match}, {K: "status", V: a.Status}, {K: "deleted", V: deleted}, {K: "suspended_via", V: nullable(a.SuspendedVia)},
		{K: "suspended_reason", V: nullable(a.SuspendedReason)}, {K: "owner_id", V: a.owner.ID}, {K: "owner_email", V: a.owner.Email}, {K: "owner_status", V: a.owner.Status},
		{K: "owner_is_admin", V: a.owner.Admin()}, {K: "project_id", V: number(a.ProjectID)}, {K: "project", V: a.project}, {K: "alerts", V: abuseOut(about)},
		{K: "cpu_limit_m", V: limit}, {K: "cpu_window_hours", V: cpuHours}, {K: "cpu", V: cpu}, {K: "traffic_sampling_enabled", V: s.cfg.Work.Traffic},
		{K: "traffic_window_hours", V: trafficHours}, {K: "traffic", V: traffic}}}, nil
}

// ackApp acknowledges every open alert about an app.
func (s *Server) ackApp(r *request) (*response, error) {
	id, err := r.id("app_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if found, err := store.AnyApps(ctx, s.db, "id = ?", id); err != nil {
		return nil, err
	} else if len(found) == 0 {
		return nil, fail(404, "App not found.")
	}
	in, args := store.In(abuseKinds)
	open, err := store.Alerts(ctx, s.db, "acknowledged_at IS NULL AND subject_type = 'app' AND subject_id = ? AND kind IN "+in+" ORDER BY id LIMIT ?",
		slices.Concat([]any{fmt.Sprint(id)}, args, []any{appAlertsShown})...)
	if err != nil {
		return nil, err
	}
	for _, a := range open {
		if _, err := store.AckAlert(ctx, s.db, a, r.user.ID); err != nil {
			return nil, err
		}
	}
	s.db.Audit(ctx, r.user, "", "abuse.acknowledge_all", "app", id, fmt.Sprintf("alerts=%d", len(open)))
	return &response{status: 200, value: pyjson.Obj{{K: "acknowledged", V: len(open)}}}, nil
}
