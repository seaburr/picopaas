package store

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// Suspensions (docs/design/suspensions.md, app/projects.py). Every function here runs in the caller's transaction.

// Stop is who stopped something and why.
type Stop struct {
	By     int64
	Reason any // nil or a string
}

// OwnApps matches the live apps of one user's personal project, and old apps without a project that they created. Its two
// arguments come from OwnArgs. Apps in shared projects belong to the team.
const OwnApps = "deleted_at IS NULL AND (project_id = (SELECT id FROM projects WHERE slug = ?) OR (project_id IS NULL AND owner_id = ?))"

func OwnArgs(userID int64) []any { return []any{personalSlug(userID), userID} }

func personalSlug(userID int64) string { return fmt.Sprintf("personal-%d", userID) }

// Personal returns a user's personal project, soft-deleted or not, and creates it for an account that predates them.
func (db *DB) Personal(ctx context.Context, userID int64) (*Project, error) {
	for {
		ps, err := Projects(ctx, db, "WHERE p.slug = ?", personalSlug(userID))
		if err != nil {
			return nil, err
		}
		if len(ps) > 0 {
			return ps[0], nil
		}
		if err := db.Tx(ctx, func(tx *Tx) error {
			_, err := db.insertProject(ctx, tx, "Personal", personalSlug(userID), true, userID)
			return err
		}); err != nil {
			return nil, err
		}
	}
}

// SuspendApps stops the matching live apps that aren't suspended yet; those keep their own reason. Returns how many.
func (db *DB) SuspendApps(ctx context.Context, tx *Tx, by Stop, via string, where literal, args ...any) (int, error) {
	ids, err := List(ctx, tx, func(id *int64) []any { return []any{id} }, "SELECT id FROM apps WHERE status != 'suspended' AND "+where+" ORDER BY id", args...)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE apps SET status = 'suspended', status_detail = NULL, suspended_via = ?, suspended_at = ?, "+
			"suspended_by = ?, suspended_reason = ? WHERE id = ?", via, Now(), by.By, by.Reason, *id); err != nil {
			return 0, err
		}
		if err := db.Notify(ctx, tx, *id, "app_suspended", "The app was suspended and is not running."); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// RestoreApps requeues the matching live apps that a suspension of this kind stopped. Returns how many.
func RestoreApps(ctx context.Context, tx *Tx, via string, where literal, args ...any) (int, error) {
	res, err := tx.ExecContext(ctx, "UPDATE apps SET status = 'pending', status_detail = NULL, suspended_via = NULL, suspended_at = NULL, "+
		"suspended_by = NULL, suspended_reason = NULL, error_count = 0, last_attempt_at = NULL, error_retryable = TRUE "+
		"WHERE status = 'suspended' AND suspended_via = ? AND "+where, append([]any{via}, args...)...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// SuspendProject suspends a project and its live apps. byUser marks a personal project suspended because its owner was;
// kill is the user whose "suspend everything" did it, or nil. Returns how many apps were stopped.
func (db *DB) SuspendProject(ctx context.Context, tx *Tx, id int64, by Stop, byUser bool, kill any) (int, error) {
	// a suspension taken over from another cause keeps its kill mark, so restore-all still finds it
	if _, err := tx.ExecContext(ctx, "UPDATE projects SET status = 'suspended', suspended_at = ?, suspended_by = ?, suspended_reason = ?, "+
		"suspended_by_user = ?, suspended_kill_user_id = COALESCE(?, suspended_kill_user_id) WHERE id = ?", Now(), by.By, by.Reason, byUser, kill, id); err != nil {
		return 0, err
	}
	via := "project"
	if byUser {
		via = "user"
	}
	return db.SuspendApps(ctx, tx, by, via, "deleted_at IS NULL AND project_id = ?", id)
}

// UnsuspendProject lifts a project's suspension and restores only the apps it stopped (via "project" or "user").
func UnsuspendProject(ctx context.Context, tx *Tx, id int64, via string) (int, error) {
	if _, err := tx.ExecContext(ctx, "UPDATE projects SET status = 'active', suspended_at = NULL, suspended_by = NULL, suspended_reason = NULL, "+
		"suspended_by_user = FALSE, suspended_kill_user_id = NULL WHERE id = ?", id); err != nil {
		return 0, err
	}
	return RestoreApps(ctx, tx, via, "deleted_at IS NULL AND project_id = ?", id)
}

const notifyMessageMax = 300

// Notify queues an event for the app's channels that subscribe to it, at most once per channel and throttle window. A
// problem with notifications never stops the change they are about, so everything here is undone and logged instead.
func (db *DB) Notify(ctx context.Context, tx *Tx, appID int64, event, message string) error {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT notify"); err != nil {
		return err
	}
	if err := db.enqueue(ctx, tx, appID, event, message); err != nil {
		slog.Error("could not queue a notification", "event", event, "app", appID, "err", err)
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT notify"); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT notify")
	return err
}

func (db *DB) enqueue(ctx context.Context, tx *Tx, appID int64, event, message string) error {
	type channel struct {
		id     int64
		events []byte
	}
	channels, err := List(ctx, tx, func(c *channel) []any { return []any{&c.id, &c.events} },
		"SELECT id, events FROM notification_channels WHERE app_id = ? AND enabled = TRUE ORDER BY id", appID)
	if err != nil {
		return err
	}
	now := Now()
	for _, c := range channels {
		var events []string
		if err := json.Unmarshal(c.events, &events); err != nil {
			return err
		}
		if !slices.Contains(events, event) {
			continue
		}
		recent, err := Count(ctx, tx, "SELECT COUNT(*) FROM notification_outbox WHERE channel_id = ? AND event = ? AND created_at >= ?",
			c.id, event, At(now.Add(-db.NotifyThrottle)))
		if err != nil {
			return err
		}
		if recent > 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO notification_outbox (channel_id, app_id, event, message, status, attempts, next_attempt_at, "+
			"created_at) VALUES (?, ?, ?, ?, 'pending', 0, ?, ?)", c.id, appID, event, Cut(message, notifyMessageMax), now, now); err != nil {
			return err
		}
	}
	return nil
}

// Alert is a security alert for the platform's administrators (app/security_alerts.py).
type Alert struct {
	Kind, Severity, Key, Message string
	SubjectType, SubjectID       any
	Evidence                     pyjson.Obj
	First, Last                  time.Time
}

var severity = map[string]int{"low": 0, "medium": 1, "high": 2}

// RaiseAlert merges into the open alert with the same key, or opens one. Evidence that isn't newer than what the open or
// an acknowledged alert has already seen changes nothing.
func (db *DB) RaiseAlert(ctx context.Context, a Alert) error {
	evidence, err := pyjson.Marshal(a.Evidence, pyjson.Default)
	if err != nil {
		return err
	}
	msg, last := Cut(a.Message, 255), At(a.Last)
	return db.Tx(ctx, func(tx *Tx) error {
		type open struct {
			id       int64
			seen     Time
			severity string
		}
		rows, err := List(ctx, tx, func(o *open) []any { return []any{&o.id, &o.seen, &o.severity} },
			"SELECT id, last_seen, severity FROM security_alerts WHERE dedupe_key = ?", a.Key)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			o := rows[0]
			if !last.After(o.seen.Time) {
				return nil
			}
			sev := o.severity
			if severity[a.Severity] > severity[sev] {
				sev = a.Severity
			}
			_, err := tx.ExecContext(ctx, "UPDATE security_alerts SET `count` = `count` + 1, last_seen = ?, message = ?, evidence = ?, severity = ? WHERE id = ?",
				last, msg, string(evidence), sev, o.id)
			return err
		}
		var acked Time
		if err := tx.QueryRowContext(ctx, "SELECT MAX(last_seen) FROM security_alerts WHERE dedupe_key LIKE ?", a.Key+"#ack%").Scan(&acked); err != nil {
			return err
		}
		if acked.Valid && !last.After(acked.Time) {
			return nil
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO security_alerts (kind, severity, subject_type, subject_id, message, evidence, first_seen, last_seen, "+
			"`count`, dedupe_key) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?)", a.Kind, a.Severity, a.SubjectType, a.SubjectID, msg, string(evidence), At(a.First), last, a.Key)
		return err
	})
}
