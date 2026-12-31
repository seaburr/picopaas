package store

import (
	"context"
	"database/sql"
)

// What the pages of one app show about how it is doing, and what the buttons there do.

// Sample is what an app's pods used together at one time.
type Sample struct {
	At                Time
	CPUM, MemMi, Pods int64
	PerPod            sql.NullString // JSON: {pod: [cpu, memory]}
}

// Samples returns the last samples of an app, the newest first.
func Samples(ctx context.Context, q Q, appID int64, most int) ([]*Sample, error) {
	return List(ctx, q, func(s *Sample) []any { return []any{&s.At, &s.CPUM, &s.MemMi, &s.Pods, &s.PerPod} },
		"SELECT ts, cpu_m, mem_mi, pods, per_pod FROM app_metric_samples WHERE app_id = ? ORDER BY ts DESC, id DESC LIMIT ?", appID, most)
}

// Events returns what happened to an app, the newest first.
func Events(ctx context.Context, q Q, appID int64) ([]*Event, error) {
	return List(ctx, q, func(e *Event) []any { return []any{&e.ID, &e.At, &e.Dismissed, &e.Kind, &e.Message} },
		"SELECT id, at, dismissed_at, kind, message FROM app_events WHERE app_id = ? ORDER BY at DESC, id DESC", appID)
}

// DismissEvent hides an event as an alert, or shows it again when at isn't valid.
func DismissEvent(ctx context.Context, q Q, id int64, at Time) error {
	_, err := q.ExecContext(ctx, "UPDATE app_events SET dismissed_at = ? WHERE id = ?", at, id)
	return err
}

// DismissUpdateError hides the message about an app's image, unless there is another one by now.
func DismissUpdateError(ctx context.Context, q Q, a *App) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET image_update_error_dismissed = TRUE WHERE id = ? AND image_update_error = ?", a.ID, a.UpdateError)
	return err
}

// RestartApp has an app deployed again. A new nonce gives it new pods although nothing else is different. It reports false for
// an app that was suspended or deleted a moment ago.
func RestartApp(ctx context.Context, q Q, id int64, nonce string) (bool, error) {
	return one(q.ExecContext(ctx, "UPDATE apps SET restart_nonce = ?, "+Requeue+", status_detail = NULL, status_reason = NULL WHERE id = ? AND status != 'suspended' "+
		"AND deleted_at IS NULL", nonce, id))
}

// Versions are the images an app has been running, the newest first.
func Versions(ctx context.Context, q Q, appID int64) ([]*Version, error) {
	return List(ctx, q, (*Version).fields, versionsOf+"app_id = ? ORDER BY created_at DESC, id DESC", appID)
}

// UseVersion puts an app back on an image it has been running. The one it had isn't deployed again by itself.
func UseVersion(ctx context.Context, tx *Tx, a *App, v *Version) error {
	rejected := a.Digest
	if rejected.String == v.Digest {
		rejected = sql.NullString{}
	}
	_, err := tx.ExecContext(ctx, "UPDATE apps SET image = ?, image_digest = ?, run_as_uid = ?, rejected_digest = ?, "+Requeue+", status_detail = NULL, "+
		"status_reason = NULL, deploying_since = NULL, image_update_error = NULL WHERE id = ?", v.Image, v.Digest, v.RunAs, rejected, a.ID)
	return err
}

// DatabaseSize and BucketSize note a size that was just measured. Whether the app is over its limit is for the checks to say.
func DatabaseSize(ctx context.Context, q Q, appID, size int64) error {
	_, err := q.ExecContext(ctx, "UPDATE app_databases SET size_bytes = ? WHERE app_id = ?", size, appID)
	return err
}

func BucketSize(ctx context.Context, q Q, appID, size int64) error {
	_, err := q.ExecContext(ctx, "UPDATE app_storage SET size_bytes = ? WHERE app_id = ?", size, appID)
	return err
}

// VersionsOf are the Versions of some apps.
func VersionsOf(ctx context.Context, q Q, apps []int64) ([]*Version, error) {
	in, args := In(apps)
	return List(ctx, q, (*Version).fields, versionsOf+"app_id IN "+in+" ORDER BY created_at DESC, id DESC", args...)
}

// AppEvent is an Event with the app it happened to.
type AppEvent struct {
	App int64
	Event
}

// EventsSince returns what happened to some apps since a time, the oldest first.
func EventsSince(ctx context.Context, q Q, apps []int64, since Time) ([]*AppEvent, error) {
	in, args := In(apps)
	return List(ctx, q, func(e *AppEvent) []any { return []any{&e.App, &e.ID, &e.At, &e.Dismissed, &e.Kind, &e.Message} },
		"SELECT app_id, id, at, dismissed_at, kind, message FROM app_events WHERE app_id IN "+in+" AND at >= ? ORDER BY at, id", append(args, since)...)
}
