package store

import (
	"context"
	"database/sql"
	"time"
)

// Security alerts, and what the rules behind them read. RaiseAlert is in suspend.go.

// SecurityAlert is an alert as administrators see it.
type SecurityAlert struct {
	ID, Count              int64
	Kind, Severity         string
	SubjectType, SubjectID sql.NullString
	Message, Key           string
	Evidence               sql.NullString // a JSON object
	First, Last, Acked     Time
	AckedBy                sql.NullInt64
}

func (a *SecurityAlert) fields() []any {
	return []any{&a.ID, &a.Kind, &a.Severity, &a.SubjectType, &a.SubjectID, &a.Message, &a.Evidence, &a.First, &a.Last, &a.Count, &a.Key, &a.Acked, &a.AckedBy}
}

// Alerts lists alerts: where ends with the order.
func Alerts(ctx context.Context, q Q, where literal, args ...any) ([]*SecurityAlert, error) {
	return List(ctx, q, (*SecurityAlert).fields, "SELECT id, kind, severity, subject_type, subject_id, message, evidence, first_seen, last_seen, `count`, dedupe_key, "+
		"acknowledged_at, acknowledged_by FROM security_alerts WHERE "+where, args...)
}

// OpenAlerts counts the alerts that nobody acknowledged yet.
func OpenAlerts(ctx context.Context, q Q) (int, error) {
	return Count(ctx, q, "SELECT COUNT(*) FROM security_alerts WHERE acknowledged_at IS NULL")
}

// AckAlert acknowledges an open alert. Its key changes, so that newer evidence opens another one.
func AckAlert(ctx context.Context, q Q, a *SecurityAlert, by int64) (bool, error) {
	return one(q.ExecContext(ctx, "UPDATE security_alerts SET acknowledged_at = ?, acknowledged_by = ?, dedupe_key = ? WHERE id = ? AND acknowledged_at IS NULL",
		Now(), by, AckedKey(a), a.ID))
}

// PurgeAlerts deletes alerts that were acknowledged before a time, and then as many as it takes to keep at most a number of
// them: acknowledged ones first, then the least severe, then the oldest, so that many small ones can't push out a big one.
func (db *DB) PurgeAlerts(ctx context.Context, before Time, most int) error {
	if _, err := db.ExecContext(ctx, "DELETE FROM security_alerts WHERE acknowledged_at < ?", before); err != nil {
		return err
	}
	n, err := Count(ctx, db, "SELECT COUNT(*) FROM security_alerts")
	if err != nil || n <= most {
		return err
	}
	ids, err := List(ctx, db, func(id *int64) []any { return []any{id} }, "SELECT id FROM security_alerts ORDER BY CASE WHEN acknowledged_at IS NULL THEN 1 ELSE 0 END, "+
		"CASE severity WHEN 'high' THEN 2 WHEN 'medium' THEN 1 ELSE 0 END, last_seen, id LIMIT ?", n-most)
	if err != nil {
		return err
	}
	in, args := In(ids)
	_, err = db.ExecContext(ctx, "DELETE FROM security_alerts WHERE id IN "+in, args...)
	return err
}

// Entry is a line of the audit log, without its detail.
type Entry struct {
	ID            int64
	At            Time
	ActorID       sql.NullInt64
	Actor, Target sql.NullString
	Action        string
}

func (e *Entry) fields() []any {
	return []any{&e.ID, &e.At, &e.ActorID, &e.Actor, &e.Target, &e.Action}
}

// Done returns when some actions were done since a time, the oldest first.
func Done(ctx context.Context, q Q, since Time, actions ...string) ([]*Entry, error) {
	in, args := In(actions)
	return List(ctx, q, (*Entry).fields, "SELECT id, at, actor_id, actor_email, target_id, action FROM audit_log WHERE at >= ? AND action IN "+in+" ORDER BY at, id",
		append([]any{since}, args...)...)
}

// NewKeyUsers returns what everyone did since a time who made an API key since then, and which users' keys ran into the rate
// limit: at most a number of lines, the oldest first.
func NewKeyUsers(ctx context.Context, q Q, since Time, most int) ([]*Entry, error) {
	return List(ctx, q, (*Entry).fields, "SELECT id, at, actor_id, actor_email, target_id, action FROM audit_log WHERE at >= ? AND (action = 'api_key.rate_limited' OR "+
		"actor_id IN (SELECT actor_id FROM audit_log WHERE action = 'apikey.create' AND at >= ? AND actor_id IS NOT NULL)) ORDER BY at, id LIMIT ?", since, since, most)
}

// Throttle is one of the counters of failed attempts.
type Throttle struct {
	Start Time
	Count int64
}

// Throttles returns the counters whose key starts with a prefix, that began since a time and got to a count.
func Throttles(ctx context.Context, q Q, prefix string, since Time, least int) ([]*Throttle, error) {
	return List(ctx, q, func(t *Throttle) []any { return []any{&t.Start, &t.Count} },
		"SELECT window_start, `count` FROM auth_throttle WHERE `key` LIKE ? AND window_start >= ? AND `count` >= ?", prefix+"%", since, least)
}

// Spent is what one call of a model cost.
type Spent struct {
	Project int64
	User    sql.NullInt64
	USD     float64
	At      Time
	Owner   bool // whether the user owns the project
}

func KaisenSpending(ctx context.Context, q Q, since Time) ([]*Spent, error) {
	return List(ctx, q, func(s *Spent) []any { return []any{&s.Project, &s.User, &s.USD, &s.At, &s.Owner} },
		"SELECT e.project_id, e.user_id, e.usd, e.at, EXISTS (SELECT 1 FROM project_members m WHERE m.project_id = e.project_id AND m.user_id = e.user_id AND m.role = 'owner') "+
			"FROM kaisen_events e WHERE e.at >= ? ORDER BY e.at, e.id", since)
}

// Traffic is what an app's pods had received and sent in all at one time.
type Traffic struct {
	App    int64
	At     Time
	RX, TX int64
}

func (t *Traffic) fields() []any { return []any{&t.App, &t.At, &t.RX, &t.TX} }

// AllTraffic returns the samples of every app since a time, by app and then the oldest first.
func AllTraffic(ctx context.Context, q Q, since Time) ([]*Traffic, error) {
	return List(ctx, q, (*Traffic).fields, "SELECT s.app_id, s.ts, s.rx_bytes, s.tx_bytes FROM app_traffic_samples s JOIN apps a ON a.id = s.app_id "+
		"WHERE s.ts >= ? AND a.deleted_at IS NULL ORDER BY s.app_id, s.ts, s.id", since)
}

// AppTraffic returns the samples of one app since a time, the oldest first.
func AppTraffic(ctx context.Context, q Q, appID int64, since Time, most int) ([]*Traffic, error) {
	return List(ctx, q, (*Traffic).fields, "SELECT app_id, ts, rx_bytes, tx_bytes FROM app_traffic_samples WHERE app_id = ? AND ts >= ? ORDER BY ts, id LIMIT ?",
		appID, since, most)
}

// AddTraffic stores new samples and deletes the ones from before a time.
func (db *DB) AddTraffic(ctx context.Context, all []Traffic, before Time) error {
	return db.Tx(ctx, func(tx *Tx) error {
		for _, t := range all {
			if _, err := tx.ExecContext(ctx, "INSERT INTO app_traffic_samples (app_id, ts, rx_bytes, tx_bytes) VALUES (?, ?, ?, ?)", t.App, t.At, t.RX, t.TX); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM app_traffic_samples WHERE ts < ?", before)
		return err
	})
}

// AppSample is a Sample with the app it is of.
type AppSample struct {
	App int64
	Sample
}

// AllSamples returns the samples of every app since a time, by app and then the oldest first.
func AllSamples(ctx context.Context, q Q, since Time) ([]*AppSample, error) {
	return List(ctx, q, func(s *AppSample) []any { return []any{&s.App, &s.At, &s.CPUM, &s.MemMi, &s.Pods, &s.PerPod} },
		"SELECT s.app_id, s.ts, s.cpu_m, s.mem_mi, s.pods, s.per_pod FROM app_metric_samples s JOIN apps a ON a.id = s.app_id "+
			"WHERE s.ts >= ? AND a.deleted_at IS NULL ORDER BY s.app_id, s.ts, s.id", since)
}

// SamplesOf is AllSamples for some apps.
func SamplesOf(ctx context.Context, q Q, apps []int64, since Time) ([]*AppSample, error) {
	in, args := In(apps)
	return List(ctx, q, func(s *AppSample) []any { return []any{&s.App, &s.At, &s.CPUM, &s.MemMi, &s.Pods, &s.PerPod} },
		"SELECT app_id, ts, cpu_m, mem_mi, pods, per_pod FROM app_metric_samples WHERE app_id IN "+in+" AND ts >= ? ORDER BY app_id, ts, id", append(args, since)...)
}

// SamplesSince returns the samples of one app since a time, the oldest first.
func SamplesSince(ctx context.Context, q Q, appID int64, since Time, most int) ([]*Sample, error) {
	return List(ctx, q, func(s *Sample) []any { return []any{&s.At, &s.CPUM, &s.MemMi, &s.Pods, &s.PerPod} },
		"SELECT ts, cpu_m, mem_mi, pods, per_pod FROM app_metric_samples WHERE app_id = ? AND ts >= ? ORDER BY ts, id LIMIT ?", appID, since, most)
}

// AddSample stores a sample and keeps the last ones of the app.
func (db *DB) AddSample(ctx context.Context, s *AppSample, keep int) error {
	return db.Tx(ctx, func(tx *Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO app_metric_samples (app_id, ts, cpu_m, mem_mi, pods, per_pod) VALUES (?, ?, ?, ?, ?, ?)",
			s.App, s.At, s.CPUM, s.MemMi, s.Pods, s.PerPod); err != nil {
			return err
		}
		old, err := List(ctx, tx, func(id *int64) []any { return []any{id} },
			"SELECT id FROM app_metric_samples WHERE app_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?", s.App, keep)
		if err != nil || len(old) == 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM app_metric_samples WHERE app_id = ? AND id <= ?", s.App, *old[0])
		return err
	})
}

// ForgetSamples deletes what was measured of apps that are deleted by now.
func ForgetSamples(ctx context.Context, q Q) error {
	if _, err := q.ExecContext(ctx, "DELETE FROM app_metric_samples WHERE app_id IN (SELECT id FROM apps WHERE deleted_at IS NOT NULL)"); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, "DELETE FROM app_traffic_samples WHERE app_id IN (SELECT id FROM apps WHERE deleted_at IS NOT NULL)")
	return err
}

// ago is a time before now.
func (t Time) Ago(d time.Duration) Time { return At(t.Add(-d)) }
