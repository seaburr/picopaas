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

// Backups are the backup settings of an app and how its last ones went.
type Backups struct {
	Enabled, Locked            bool // Locked: by an administrator
	Schedule                   string
	Most                       sql.NullInt64 // bytes; NULL is the platform's limit
	Next, Succeeded, CreatedAt Time
	Status                     sql.NullString // of the last one, whatever it was of
	Database, Volume, Bucket   PartBackup
}

// PartBackup is the last backup of one part of an app's data, and how much all of that part's take.
type PartBackup struct {
	At     Time
	Status sql.NullString
	Bytes  int64
}

// BackupsOf returns nil for an app that has never had anything to do with backups.
func BackupsOf(ctx context.Context, q Q, appID int64) (*Backups, error) {
	b := &Backups{}
	fields := []any{&b.Enabled, &b.Locked, &b.Schedule, &b.Most, &b.Next, &b.Succeeded, &b.CreatedAt, &b.Status}
	for _, p := range []*PartBackup{&b.Database, &b.Volume, &b.Bucket} {
		fields = append(fields, &p.At, &p.Status, &p.Bytes)
	}
	return none(b, q.QueryRowContext(ctx, "SELECT enabled, admin_disabled, schedule, max_bytes_override, next_backup_at, last_success_at, created_at, last_status, "+
		"db_last_backup_at, db_last_status, db_repo_bytes, vol_last_backup_at, vol_last_status, vol_repo_bytes, bucket_last_backup_at, bucket_last_status, "+
		"bucket_repo_bytes FROM app_backup_config WHERE app_id = ?", appID).Scan(fields...))
}
