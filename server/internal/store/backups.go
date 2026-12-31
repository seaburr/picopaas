package store

import (
	"context"
	"database/sql"
	"slices"
	"time"
)

// Backups are the backup settings of an app and how its last ones went.
type Backups struct {
	AppID                    int64
	Enabled, Locked          bool // Locked: by an administrator
	Why                      sql.NullString
	Schedule                 string        // daily, weekly or off
	Most                     sql.NullInt64 // bytes; NULL is the platform's limit
	Password                 sql.NullString
	Next, CreatedAt          Time
	At, Succeeded            Time           // of the last one, whatever it was of, and of the last good one
	Status, Error            sql.NullString // of the last one
	Database, Volume, Bucket PartBackup
	KeptUntil, Purged        Time // for a deleted app
}

// PartBackup is the last backup of one part of an app's data, and how much all of that part's take.
type PartBackup struct {
	At            Time
	Status, Error sql.NullString
	Added         sql.NullInt64 // bytes that the last good one added
	Bytes         int64
}

func (p *PartBackup) fields() []any { return []any{&p.At, &p.Status, &p.Error, &p.Added, &p.Bytes} }

// Size is how much all of an app's backups take.
func (b *Backups) Size() int64 {
	if b == nil {
		return 0
	}
	return b.Database.Bytes + b.Volume.Bytes + b.Bucket.Bytes
}

func (b *Backups) fields() []any {
	f := []any{&b.AppID, &b.Enabled, &b.Locked, &b.Why, &b.Schedule, &b.Most, &b.Password, &b.Next, &b.CreatedAt, &b.At, &b.Succeeded, &b.Status, &b.Error, &b.KeptUntil, &b.Purged}
	for _, p := range []*PartBackup{&b.Database, &b.Volume, &b.Bucket} {
		f = append(f, p.fields()...)
	}
	return f
}

// BackupsWhere lists the backup settings that match a condition on c, or on a: their apps, deleted ones too.
func BackupsWhere(ctx context.Context, q Q, where literal, args ...any) ([]*Backups, error) {
	return List(ctx, q, (*Backups).fields, "SELECT c.app_id, c.enabled, c.admin_disabled, c.admin_disabled_reason, c.schedule, c.max_bytes_override, c.repo_password_enc, "+
		"c.next_backup_at, c.created_at, c.last_backup_at, c.last_success_at, c.last_status, c.last_error, c.deleted_retention_until, c.purged_at, "+
		"c.db_last_backup_at, c.db_last_status, c.db_last_error, c.db_last_bytes, c.db_repo_bytes, "+
		"c.vol_last_backup_at, c.vol_last_status, c.vol_last_error, c.vol_last_bytes, c.vol_repo_bytes, "+
		"c.bucket_last_backup_at, c.bucket_last_status, c.bucket_last_error, c.bucket_last_bytes, c.bucket_repo_bytes "+
		"FROM app_backup_config c JOIN apps a ON a.id = c.app_id WHERE "+where, args...)
}

// BackupsOf returns nil for an app that has never had anything to do with backups.
func BackupsOf(ctx context.Context, q Q, appID int64) (*Backups, error) {
	return first(BackupsWhere(ctx, q, "c.app_id = ?", appID))
}

func first[T any](all []*T, err error) (*T, error) {
	if err != nil || len(all) == 0 {
		return nil, err
	}
	return all[0], nil
}

// WithBackups runs fn in a transaction that holds an app's backup settings, which is what everything that starts or ends one
// of its backups takes first (K171, K174). They are made if there are none: enabled says how.
func (db *DB) WithBackups(ctx context.Context, appID int64, enabled bool, now Time, fn func(*Tx, *Backups) error) error {
	if err := db.EnsureBackups(ctx, appID, enabled, now); err != nil {
		return err
	}
	return db.HoldBackups(ctx, appID, fn)
}

// HoldBackups is WithBackups for an app that may have no settings: then fn gets nil.
func (db *DB) HoldBackups(ctx context.Context, appID int64, fn func(*Tx, *Backups) error) error {
	return db.Tx(ctx, func(tx *Tx) error {
		if _, err := List(ctx, tx, func(id *int64) []any { return []any{id} }, "SELECT app_id FROM app_backup_config WHERE app_id = ?"+db.ForUpdate(), appID); err != nil {
			return err
		}
		b, err := BackupsOf(ctx, tx, appID)
		if err != nil {
			return err
		}
		return fn(tx, b)
	})
}

// EnsureBackups makes the backup settings of an app that has none. The first backup is due right away.
func (db *DB) EnsureBackups(ctx context.Context, appID int64, enabled bool, now Time) error {
	n, err := Count(ctx, db, "SELECT COUNT(*) FROM app_backup_config WHERE app_id = ?", appID)
	if err != nil || n > 0 {
		return err
	}
	_, err = db.ExecContext(ctx, "INSERT INTO app_backup_config (app_id, enabled, schedule, admin_disabled, next_backup_at, db_repo_bytes, vol_repo_bytes, bucket_repo_bytes, created_at) "+
		"VALUES (?, ?, 'daily', FALSE, ?, 0, 0, 0, ?)", appID, enabled, now, Now())
	if err != nil && IsIntegrity(err) { // someone else just did
		return nil
	}
	return err
}

// SaveBackups stores how an app's backups went. What its owner and the administrators set stays as it is.
func SaveBackups(ctx context.Context, tx *Tx, b *Backups) error {
	args := []any{b.At, b.Succeeded, b.Status, b.Error, b.KeptUntil, b.Purged}
	for _, p := range []*PartBackup{&b.Database, &b.Volume, &b.Bucket} {
		args = append(args, p.At, p.Status, p.Error, p.Added, p.Bytes)
	}
	_, err := tx.ExecContext(ctx, "UPDATE app_backup_config SET last_backup_at = ?, last_success_at = ?, last_status = ?, last_error = ?, deleted_retention_until = ?, purged_at = ?, "+
		"db_last_backup_at = ?, db_last_status = ?, db_last_error = ?, db_last_bytes = ?, db_repo_bytes = ?, "+
		"vol_last_backup_at = ?, vol_last_status = ?, vol_last_error = ?, vol_last_bytes = ?, vol_repo_bytes = ?, "+
		"bucket_last_backup_at = ?, bucket_last_status = ?, bucket_last_error = ?, bucket_last_bytes = ?, bucket_repo_bytes = ? WHERE app_id = ?", append(args, b.AppID)...)
	return err
}

// NextBackup sets when an app's next backup is due.
func NextBackup(ctx context.Context, q Q, appID int64, at Time) error {
	_, err := q.ExecContext(ctx, "UPDATE app_backup_config SET next_backup_at = ? WHERE app_id = ?", at, appID)
	return err
}

// BackupPassword stores the encrypted password of an app's repositories if it has none yet, and returns the one it has.
func BackupPassword(ctx context.Context, q Q, appID int64, token string) (string, error) {
	if _, err := q.ExecContext(ctx, "UPDATE app_backup_config SET repo_password_enc = ? WHERE app_id = ? AND repo_password_enc IS NULL", token, appID); err != nil {
		return "", err
	}
	err := q.QueryRowContext(ctx, "SELECT repo_password_enc FROM app_backup_config WHERE app_id = ?", appID).Scan(&token)
	return token, err
}

// AllBackupBytes is how much the backups of all apps take.
func AllBackupBytes(ctx context.Context, q Q) (n int64, err error) {
	err = q.QueryRowContext(ctx, "SELECT COALESCE(SUM(db_repo_bytes + vol_repo_bytes + bucket_repo_bytes), 0) FROM app_backup_config").Scan(&n)
	return n, err
}

// BackupRun is one job for an app's backups.
type BackupRun struct {
	ID, AppID                      int64
	Kind                           string // db, bucket, volume, or package: a download of a whole backup
	Trigger                        string // scheduled, manual or final: a backup; purge, restore, export, delete or prune
	Status                         string // queued, running, succeeded, failed; deleting and deleted for a backup, expired for an export
	CreatedAt, StartedAt, Finished Time
	Added, Repo                    sql.NullInt64  // bytes: of this run (an export's size), and of the repository after it
	Snapshot                       sql.NullString // restic's short id
	Expired                        Time           // when the retention rules removed the snapshot
	Error, Job, Key                sql.NullString // Key is the object that an export is in
	Source, Set                    sql.NullInt64  // the run this one restores, exports or deletes; the backup it is a part of
}

func (r *BackupRun) fields() []any {
	return []any{&r.ID, &r.AppID, &r.Kind, &r.Trigger, &r.Status, &r.CreatedAt, &r.StartedAt, &r.Finished, &r.Added, &r.Repo, &r.Snapshot, &r.Expired, &r.Error, &r.Job,
		&r.Key, &r.Source, &r.Set}
}

// BackupRuns lists the runs that match a condition; it may end with an order and a limit.
func BackupRuns(ctx context.Context, q Q, where literal, args ...any) ([]*BackupRun, error) {
	return List(ctx, q, (*BackupRun).fields, "SELECT id, app_id, kind, `trigger`, status, created_at, started_at, finished_at, bytes_added, repo_bytes, snapshot_id, snapshot_expired_at, "+
		"error, job_name, export_key, source_run_id, set_id FROM backup_runs WHERE "+where, args...)
}

// OneBackupRun returns the first run that matches, or nil.
func OneBackupRun(ctx context.Context, q Q, where literal, args ...any) (*BackupRun, error) {
	return first(BackupRuns(ctx, q, where+" LIMIT 1", args...))
}

// AddBackupRun queues a run and sets its id.
func (db *DB) AddBackupRun(ctx context.Context, q Q, r *BackupRun) (err error) {
	r.Status = "queued"
	r.ID, err = db.Insert(ctx, q, "INSERT INTO backup_runs (app_id, kind, `trigger`, status, created_at, export_key, source_run_id, set_id) VALUES (?, ?, ?, 'queued', ?, ?, ?, ?)",
		r.AppID, r.Kind, r.Trigger, r.CreatedAt, r.Key, r.Source, r.Set)
	return err
}

// SaveBackupRun stores what changed about a run, if it is still in the state was. It reports whether it is.
func SaveBackupRun(ctx context.Context, q Q, r *BackupRun, was string) (bool, error) {
	return one(q.ExecContext(ctx, "UPDATE backup_runs SET status = ?, started_at = ?, finished_at = ?, bytes_added = ?, repo_bytes = ?, snapshot_id = ?, snapshot_expired_at = ?, "+
		"error = ?, job_name = ?, export_key = ? WHERE id = ? AND status = ?", r.Status, r.StartedAt, r.Finished, r.Added, r.Repo, r.Snapshot, r.Expired, r.Error, r.Job, r.Key, r.ID, was))
}

// BackupSet is one backup: the runs of all parts of an app's data that were asked for together.
type BackupSet struct {
	ID, AppID     int64
	Trigger       string
	CreatedAt     Time
	Deletion      sql.NullString // deleting or deleted
	Image, Digest sql.NullString // what the app was running
}

func (s *BackupSet) fields() []any {
	return []any{&s.ID, &s.AppID, &s.Trigger, &s.CreatedAt, &s.Deletion, &s.Image, &s.Digest}
}

// BackupSets lists the backups that match a condition; it may end with an order and a limit.
func BackupSets(ctx context.Context, q Q, where literal, args ...any) ([]*BackupSet, error) {
	return List(ctx, q, (*BackupSet).fields, "SELECT id, app_id, `trigger`, created_at, delete_status, image, image_digest FROM backup_sets WHERE "+where, args...)
}

// OneBackupSet returns the backup with this id, or nil.
func OneBackupSet(ctx context.Context, q Q, id int64) (*BackupSet, error) {
	return first(BackupSets(ctx, q, "id = ?", id))
}

// AddBackupSet stores a backup and sets its id.
func (db *DB) AddBackupSet(ctx context.Context, q Q, s *BackupSet) (err error) {
	s.ID, err = db.Insert(ctx, q, "INSERT INTO backup_sets (app_id, `trigger`, created_at, image, image_digest) VALUES (?, ?, ?, ?, ?)", s.AppID, s.Trigger, s.CreatedAt, s.Image, s.Digest)
	return err
}

// SetDeletion stores how far the deletion of a backup is; an invalid state means that it isn't being deleted (anymore).
func SetDeletion(ctx context.Context, q Q, id int64, state sql.NullString) error {
	_, err := q.ExecContext(ctx, "UPDATE backup_sets SET delete_status = ? WHERE id = ?", state, id)
	return err
}

// PlatformBackup is one job for the backups of the platform's own database.
type PlatformBackup struct {
	ID                             int64
	Trigger, Status                string // scheduled, manual, export or prune; queued, running, succeeded or failed
	CreatedAt, StartedAt, Finished Time
	Added, Repo                    sql.NullInt64
	Snapshot, Error, Job           sql.NullString
	By                             sql.NullInt64 // who asked for an export; nobody else may have it
}

func (r *PlatformBackup) fields() []any {
	return []any{&r.ID, &r.Trigger, &r.Status, &r.CreatedAt, &r.StartedAt, &r.Finished, &r.Added, &r.Repo, &r.Snapshot, &r.Error, &r.Job, &r.By}
}

// PlatformBackups lists the runs that match a condition; it may end with an order and a limit.
func PlatformBackups(ctx context.Context, q Q, where literal, args ...any) ([]*PlatformBackup, error) {
	return List(ctx, q, (*PlatformBackup).fields, "SELECT id, `trigger`, status, created_at, started_at, finished_at, bytes_added, repo_bytes, snapshot_id, error, job_name, requested_by "+
		"FROM platform_backup_runs WHERE "+where, args...)
}

// OnePlatformBackup returns the first run that matches, or nil.
func OnePlatformBackup(ctx context.Context, q Q, where literal, args ...any) (*PlatformBackup, error) {
	return first(PlatformBackups(ctx, q, where+" LIMIT 1", args...))
}

// AddPlatformBackup queues a run and sets its id.
func (db *DB) AddPlatformBackup(ctx context.Context, q Q, r *PlatformBackup) (err error) {
	r.Status = "queued"
	r.ID, err = db.Insert(ctx, q, "INSERT INTO platform_backup_runs (`trigger`, status, created_at, snapshot_id, requested_by) VALUES (?, 'queued', ?, ?, ?)",
		r.Trigger, r.CreatedAt, r.Snapshot, r.By)
	return err
}

// SavePlatformBackup is SaveBackupRun for a run of the platform.
func SavePlatformBackup(ctx context.Context, q Q, r *PlatformBackup, was string) (bool, error) {
	return one(q.ExecContext(ctx, "UPDATE platform_backup_runs SET status = ?, started_at = ?, finished_at = ?, bytes_added = ?, repo_bytes = ?, snapshot_id = ?, error = ?, job_name = ? "+
		"WHERE id = ? AND status = ?", r.Status, r.StartedAt, r.Finished, r.Added, r.Repo, r.Snapshot, r.Error, r.Job, r.ID, was))
}

// VolumeUse stores how full an app's volume was found to be.
func VolumeUse(ctx context.Context, q Q, appID, used int64, at Time) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET volume_used_bytes = ?, volume_used_at = ? WHERE id = ?", used, at, appID)
	return err
}

// Measurement is a job that measures an app's volume.
type Measurement struct {
	AppID   int64
	Job     string
	Started Time
}

// Measurements are the ones going on.
func Measurements(ctx context.Context, q Q) ([]*Measurement, error) {
	return List(ctx, q, func(m *Measurement) []any { return []any{&m.AppID, &m.Job, &m.Started} },
		"SELECT id, volume_stat_job, volume_stat_at FROM apps WHERE volume_stat_job IS NOT NULL ORDER BY id")
}

// Measuring notes that a job measures an app's volume since a time; "" when it couldn't be started.
func Measuring(ctx context.Context, q Q, appID int64, job string, since Time) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET volume_stat_job = ?, volume_stat_at = ? WHERE id = ?", sql.NullString{String: job, Valid: job != ""}, since, appID)
	return err
}

// Measured notes that no job measures an app's volume anymore.
func Measured(ctx context.Context, q Q, appID int64) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET volume_stat_job = NULL WHERE id = ?", appID)
	return err
}

// Setting reads a value that the platform keeps for itself among its settings, "" when there is none.
func Setting(ctx context.Context, q Q, key string) (string, error) {
	var v string
	s, err := none(&v, q.QueryRowContext(ctx, "SELECT value FROM platform_settings WHERE `key` = ?", key).Scan(&v))
	if s == nil {
		return "", err
	}
	return v, err
}

// SaveSetting stores one. With keep, a value that is there already stays.
func (db *DB) SaveSetting(ctx context.Context, key, value string, at Time, keep bool) error {
	if !keep {
		if ok, err := one(db.ExecContext(ctx, "UPDATE platform_settings SET value = ?, updated_at = ? WHERE `key` = ?", value, at, key)); ok || err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, "INSERT INTO platform_settings (`key`, value, updated_at, updated_by) VALUES (?, ?, ?, 'system')", key, value, at)
	if err != nil && IsIntegrity(err) {
		return nil
	}
	return err
}

// ForgetPlatformBackups drops all but the newest backups of the platform's database, and other runs that ended before a time.
func ForgetPlatformBackups(ctx context.Context, tx *Tx, most int, before Time) error {
	const isBackup = "`trigger` NOT IN ('export', 'prune')"
	runs, err := PlatformBackups(ctx, tx, isBackup+" ORDER BY id DESC LIMIT ?", most)
	if err != nil {
		return err
	}
	if len(runs) == most {
		if _, err := tx.ExecContext(ctx, "DELETE FROM platform_backup_runs WHERE "+isBackup+" AND id < ?", runs[most-1].ID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM platform_backup_runs WHERE `trigger` IN ('export', 'prune') AND status NOT IN ('queued', 'running') AND created_at < ?", before)
	return err
}

// ForgetEvent drops one of an app's events, if there is one with this key.
func ForgetEvent(ctx context.Context, tx *Tx, appID int64, key string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM app_events WHERE app_id = ? AND dedupe_key = ?", appID, key)
	return err
}

// ForgetBackupSet drops a backup that has no parts.
func ForgetBackupSet(ctx context.Context, q Q, id int64) error {
	_, err := q.ExecContext(ctx, "DELETE FROM backup_sets WHERE id = ? AND id NOT IN (SELECT set_id FROM backup_runs WHERE set_id IS NOT NULL)", id)
	return err
}

// WithoutBackups are those of some ids that aren't of an app with backup settings.
func WithoutBackups(ctx context.Context, q Q, ids []int64) ([]int64, error) {
	in, args := In(ids)
	known, err := List(ctx, q, func(id *int64) []any { return []any{id} }, "SELECT app_id FROM app_backup_config WHERE app_id IN "+in, args...)
	return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool {
		return slices.ContainsFunc(known, func(k *int64) bool { return *k == id })
	}), err
}

// ConfigureBackups stores what an app's owner and the administrators set for its backups.
func ConfigureBackups(ctx context.Context, tx *Tx, b *Backups) error {
	_, err := tx.ExecContext(ctx, "UPDATE app_backup_config SET enabled = ?, schedule = ?, next_backup_at = ?, admin_disabled = ?, admin_disabled_reason = ?, max_bytes_override = ? "+
		"WHERE app_id = ?", b.Enabled, b.Schedule, b.Next, b.Locked, b.Why, b.Most, b.AppID)
	return err
}

// ManualBackups are the times since when an app's backups were asked for, the oldest first; with all, those of its whole project.
func ManualBackups(ctx context.Context, q Q, a *App, all bool, since Time) (out []time.Time, err error) {
	var where literal = "s.app_id = ?"
	id := a.ID
	if all {
		if where, id = "a.owner_id = ?", a.OwnerID; a.ProjectID.Valid {
			where, id = "a.project_id = ?", a.ProjectID.Int64
		}
	}
	times, err := List(ctx, q, func(t *Time) []any { return []any{t} }, "SELECT s.created_at FROM backup_sets s JOIN apps a ON a.id = s.app_id WHERE "+where+
		" AND s.`trigger` = 'manual' AND s.created_at > ? ORDER BY s.created_at", id, since)
	for _, t := range times {
		out = append(out, t.Time)
	}
	return out, err
}
