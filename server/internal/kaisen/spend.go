package kaisen

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// What a project spends on the model. Ports of app/kaisen/spendview.py and members.py. Every call is a row of kaisen_events:
// a run's calls belong to a build, and an "Improve brief" doesn't until a new build claims it.

const seriesDays = 30

// Windows are the spans of time that a spend view can show, and their days.
var Windows = pyjson.Obj{{K: "1d", V: 1}, {K: "7d", V: 7}, {K: "30d", V: 30}}

// Round is Python's round() to n decimals.
func Round(x float64, n int) float64 {
	v, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', n, 64), 64)
	return v
}

func ago(now time.Time, days int) store.Time { return store.At(now.AddDate(0, 0, -days)) }

func orNull(n sql.NullInt64) any {
	if n.Valid {
		return n.Int64
	}
	return nil
}

// SpendView is a project's spending in a window. A member who is no owner sees only their own share of it.
func SpendView(ctx context.Context, q store.Q, project, viewer int64, owner bool, window string, now time.Time) (pyjson.Obj, error) {
	now = now.UTC()
	days, _ := Windows.Get(window)
	since := ago(now, days.(int))

	totals := pyjson.Obj{}
	for _, w := range Windows {
		usd, err := SpentSince(ctx, q, project, ago(now, w.V.(int)).Time)
		if err != nil {
			return nil, err
		}
		totals = append(totals, pyjson.KV{K: w.K, V: Round(usd, 2)})
	}

	type build struct {
		id            int64
		usd           float64
		runs          int
		last          store.Time
		name, appName sql.NullString
		app           sql.NullInt64
		deleted, gone store.Time
	}
	rows, err := store.List(ctx, q, func(b *build) []any {
		return []any{&b.id, &b.usd, &b.runs, &b.last, &b.name, &b.deleted, &b.app, &b.appName, &b.gone}
	},
		"SELECT e.build_id, SUM(e.usd), COUNT(DISTINCT e.run_id), MAX(e.`at`), b.name, b.deleted_at, a.id, a.name, a.deleted_at FROM kaisen_events e "+
			"LEFT JOIN kaisen_builds b ON b.id = e.build_id LEFT JOIN apps a ON a.id = b.app_id WHERE e.project_id = ? AND e.`at` >= ? AND e.build_id IS NOT NULL "+
			"GROUP BY e.build_id, b.name, b.deleted_at, a.id, a.name, a.deleted_at ORDER BY SUM(e.usd) DESC, e.build_id", project, since)
	if err != nil {
		return nil, err
	}
	builds := make([]pyjson.Obj, len(rows))
	for i, b := range rows {
		title, app, name := b.name.String, any(nil), any(nil)
		if title == "" {
			title = "(deleted build)"
		}
		if b.app.Valid && !b.gone.Valid {
			app, name = b.app.Int64, orNil(b.appName)
		}
		builds[i] = pyjson.Obj{{K: "build_id", V: b.id}, {K: "build_title", V: title}, {K: "build_deleted", V: !b.name.Valid || b.deleted.Valid}, {K: "app_id", V: app}, {K: "app_name", V: name},
			{K: "usd", V: Round(b.usd, 2)}, {K: "runs", V: b.runs}, {K: "last_run_at", V: b.last.JSON()}}
	}

	var usd float64
	var calls int
	var last store.Time
	if err := q.QueryRowContext(ctx, "SELECT COALESCE(SUM(usd), 0), COUNT(*), MAX(`at`) FROM kaisen_events WHERE project_id = ? AND `at` >= ? AND build_id IS NULL", project, since).
		Scan(&usd, &calls, &last); err != nil {
		return nil, err
	}

	type member struct {
		id    sql.NullInt64
		usd   float64
		email sql.NullString
	}
	people, err := store.List(ctx, q, func(m *member) []any { return []any{&m.id, &m.usd, &m.email} },
		"SELECT e.user_id, SUM(e.usd), u.email FROM kaisen_events e LEFT JOIN users u ON u.id = e.user_id WHERE e.project_id = ? AND e.`at` >= ? AND (? = TRUE OR e.user_id = ?) "+
			"GROUP BY e.user_id, u.email ORDER BY SUM(e.usd) DESC, e.user_id", project, since, owner, viewer)
	if err != nil {
		return nil, err
	}
	members, scope := make([]pyjson.Obj, len(people)), "self"
	for i, m := range people {
		members[i] = pyjson.Obj{{K: "user_id", V: orNull(m.id)}, {K: "email", V: orNil(m.email)}, {K: "usd", V: Round(m.usd, 2)}}
	}
	if owner {
		scope = "all"
	}

	type day struct {
		date string
		usd  float64
	}
	start := Midnight(now).AddDate(0, 0, 1-seriesDays)
	each, err := store.List(ctx, q, func(d *day) []any { return []any{&d.date, &d.usd} },
		"SELECT CAST(DATE(`at`) AS CHAR(10)), SUM(usd) FROM kaisen_events WHERE project_id = ? AND `at` >= ? GROUP BY CAST(DATE(`at`) AS CHAR(10))", project, store.At(start))
	if err != nil {
		return nil, err
	}
	on := map[string]float64{}
	for _, d := range each {
		on[d.date] = d.usd
	}
	daily := make([]pyjson.Obj, seriesDays)
	for i := range daily {
		d := start.AddDate(0, 0, i).Format(time.DateOnly)
		daily[i] = pyjson.Obj{{K: "date", V: d}, {K: "usd", V: Round(on[d], 2)}}
	}
	return pyjson.Obj{{K: "project_id", V: project}, {K: "window", V: window}, {K: "totals", V: totals}, {K: "builds", V: builds},
		{K: "project_level", V: pyjson.Obj{{K: "usd", V: Round(usd, 2)}, {K: "calls", V: calls}, {K: "last_at", V: last.JSON()}}},
		{K: "members", V: members}, {K: "members_scope", V: scope}, {K: "daily", V: daily}}, nil
}

func money(f sql.NullFloat64) any {
	if f.Valid {
		return f.Float64
	}
	return nil
}

// Members lists what a project's members may spend and spent today. only narrows it to one of them; 0 is all.
func Members(ctx context.Context, q store.Q, project, only int64, now time.Time) ([]pyjson.Obj, error) {
	type member struct {
		id          int64
		email, role string
		day, build  sql.NullFloat64
		usd         float64
	}
	rows, err := store.List(ctx, q, func(m *member) []any { return []any{&m.id, &m.email, &m.role, &m.day, &m.build, &m.usd} },
		"SELECT u.id, u.email, m.role, l.cap_day, l.cap_build, (SELECT COALESCE(SUM(e.usd), 0) FROM kaisen_events e WHERE e.project_id = m.project_id AND e.user_id = u.id AND e.`at` >= ?) "+
			"FROM project_members m JOIN users u ON u.id = m.user_id LEFT JOIN kaisen_member_limits l ON l.project_id = m.project_id AND l.user_id = u.id "+
			"WHERE m.project_id = ? AND (? = 0 OR u.id = ?) ORDER BY u.email", store.At(Midnight(now)), project, only, only)
	out := make([]pyjson.Obj, len(rows))
	for i, m := range rows {
		out[i] = pyjson.Obj{{K: "user_id", V: m.id}, {K: "email", V: m.email}, {K: "role", V: m.role}, {K: "cap_day", V: money(m.day)}, {K: "cap_build", V: money(m.build)},
			{K: "spend_today_usd", V: Round(m.usd, 6)}}
	}
	return out, err
}

// LimitChange is one limit in a request: whether it was sent, and its value, where NULL lifts it.
type LimitChange struct {
	Sent bool
	To   sql.NullFloat64
}

// SetLimits changes a member's limits. The caller holds the project's lock.
func SetLimits(ctx context.Context, tx *store.Tx, project, user, by int64, day, build LimitChange) error {
	limits, err := Limits(ctx, tx, project)
	if err != nil {
		return err
	}
	l, exists := limits[user]
	if !exists {
		l = &Limit{User: user}
	}
	for _, c := range []struct {
		name string
		LimitChange
		to *sql.NullFloat64
	}{{"cap_day", day, &l.Day}, {"cap_build", build, &l.Build}} {
		if c.Sent && c.To.Valid && !Cap(c.To.Float64) {
			return refusal(c.name + " must be empty (no limit) or a number between 0 and 1000 (US dollars).")
		}
		if c.Sent {
			*c.to = c.To
		}
	}
	if exists {
		_, err = tx.ExecContext(ctx, "UPDATE kaisen_member_limits SET cap_day = ?, cap_build = ?, updated_by = ?, updated_at = ? WHERE project_id = ? AND user_id = ?", l.Day, l.Build, by, store.Now(), project, user)
	} else {
		_, err = tx.ExecContext(ctx, "INSERT INTO kaisen_member_limits (cap_day, cap_build, updated_by, updated_at, project_id, user_id) VALUES (?, ?, ?, ?, ?, ?)", l.Day, l.Build, by, store.Now(), project, user)
	}
	return err
}
