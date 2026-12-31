package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// App is a row of apps, without the columns that no ported route reads yet.
type App struct {
	ID, OwnerID                                           int64
	ProjectID, BuildID                                    sql.NullInt64
	Name, Hostname, Image                                 string
	Digest, Rejected                                      sql.NullString // Rejected is a digest that failed to start
	RunAs                                                 sql.NullInt64  // the uid to force; none = the image's own
	AutoUpdate                                            bool
	ImageCheckedAt                                        Time
	UpdateError                                           sql.NullString
	UpdateErrorDismissed                                  bool
	Port                                                  int64
	WantDB, WantStorage, SensitivePaths                   bool
	Engine                                                string // mysql or pg
	HealthCheck                                           bool
	HealthPath                                            string
	HealthTimeout                                         sql.NullInt64
	Status                                                string
	Detail, Reason                                        sql.NullString
	Sleeping                                              bool
	ErrorCount                                            int64
	LastAttempt                                           Time
	Retryable                                             bool
	SuspendedVia, SuspendedReason                         sql.NullString
	SuspendedAt                                           Time
	Render, RestartNonce                                  sql.NullString // Render is the hash of the manifests that are applied
	DeployingSince                                        Time
	Domain, DomainStatus, DomainToken, DomainError, Label sql.NullString // Label is the fixed platform subdomain
	DomainVerified                                        Time
	Replicas                                              int64
	VolumeGi, VolumeUsed                                  sql.NullInt64
	VolumeMount, VolumePhase                              sql.NullString
	VolumeUsedAt                                          Time // when VolumeUsed was measured
	CreatedAt, DeletedAt                                  Time

	// What an administrator set for this app; NULL is the platform default.
	CPURequestM, CPULimitM, MemRequestMi, MemLimitMi, EphemeralMi, EgressMbit sql.NullInt64
	DBConnections, DBQuotaMB, StorageQuotaMB, ImageMB                         sql.NullInt64
	// What its owner chose; NULL is all of what the app may have.
	OwnerCPUM, OwnerMemMi, OwnerEphemeralMi, OwnerStorageMB sql.NullInt64
}

const appCols = "id, owner_id, project_id, kaisen_build_id, name, hostname, image, image_digest, rejected_digest, run_as_uid, auto_update, image_checked_at, image_update_error, " +
	"image_update_error_dismissed, port, want_db, want_storage, allow_sensitive_paths, db_engine, health_check_enabled, health_check_path, " +
	"health_check_timeout_seconds, status, status_detail, status_reason, sleeping, error_count, last_attempt_at, error_retryable, suspended_via, " +
	"suspended_reason, suspended_at, custom_domain, custom_domain_status, custom_domain_token, custom_domain_error, platform_subdomain, " +
	"custom_domain_verified_at, replicas, volume_size_gi, volume_used_bytes, volume_mount_path, volume_phase, created_at, cpu_request_m, cpu_limit_m, " +
	"mem_request_mi, mem_limit_mi, ephemeral_limit_mi, egress_mbit, db_max_connections, db_quota_mb, storage_quota_mb, image_size_mb, " +
	"owner_cpu_limit_m, owner_mem_limit_mi, owner_ephemeral_limit_mi, owner_storage_quota_mb, rendered_hash, restart_nonce, deploying_since, volume_used_at, deleted_at"

func (a *App) fields() []any {
	return []any{&a.ID, &a.OwnerID, &a.ProjectID, &a.BuildID, &a.Name, &a.Hostname, &a.Image, &a.Digest, &a.Rejected, &a.RunAs, &a.AutoUpdate, &a.ImageCheckedAt, &a.UpdateError,
		&a.UpdateErrorDismissed, &a.Port, &a.WantDB, &a.WantStorage, &a.SensitivePaths, &a.Engine, &a.HealthCheck, &a.HealthPath,
		&a.HealthTimeout, &a.Status, &a.Detail, &a.Reason, &a.Sleeping, &a.ErrorCount, &a.LastAttempt, &a.Retryable, &a.SuspendedVia,
		&a.SuspendedReason, &a.SuspendedAt, &a.Domain, &a.DomainStatus, &a.DomainToken, &a.DomainError, &a.Label,
		&a.DomainVerified, &a.Replicas, &a.VolumeGi, &a.VolumeUsed, &a.VolumeMount, &a.VolumePhase, &a.CreatedAt, &a.CPURequestM, &a.CPULimitM,
		&a.MemRequestMi, &a.MemLimitMi, &a.EphemeralMi, &a.EgressMbit, &a.DBConnections, &a.DBQuotaMB, &a.StorageQuotaMB, &a.ImageMB,
		&a.OwnerCPUM, &a.OwnerMemMi, &a.OwnerEphemeralMi, &a.OwnerStorageMB, &a.Render, &a.RestartNonce, &a.DeployingSince, &a.VolumeUsedAt, &a.DeletedAt}
}

// MemberApps matches the apps a user may manage: those in their live projects, and old apps without a project that they
// created. Its two arguments are both the user's id.
const MemberApps = "(project_id IN (SELECT m.project_id FROM project_members m JOIN projects p ON p.id = m.project_id " +
	"WHERE m.user_id = ? AND p.deleted_at IS NULL) OR (project_id IS NULL AND owner_id = ?))"

// Apps lists the live apps that match a condition; it may end with an order.
func Apps(ctx context.Context, q Q, where literal, args ...any) ([]*App, error) {
	return AnyApps(ctx, q, "deleted_at IS NULL AND "+where, args...)
}

// AnyApps is Apps with the deleted ones.
func AnyApps(ctx context.Context, q Q, where literal, args ...any) ([]*App, error) {
	return List(ctx, q, (*App).fields, "SELECT "+appCols+" FROM apps WHERE "+where, args...)
}

// FindApp returns the live app that matches a condition, or nil.
func FindApp(ctx context.Context, q Q, where literal, args ...any) (*App, error) {
	as, err := Apps(ctx, q, where, args...)
	if err != nil || len(as) == 0 {
		return nil, err
	}
	return as[0], nil
}

// EnvVar is one environment variable; Token is its encrypted value.
type EnvVar struct {
	Key, Token string
	Secret     bool
}

// Usage is the last measured size of an app's database or bucket.
type Usage struct {
	Size int64
	Over bool
}

// Event is something that happened to a running app.
type Event struct {
	ID            int64
	At, Dismissed Time
	Kind, Message string
}

// AppView is an app with what its page shows besides the row itself.
type AppView struct {
	*App
	Env      []EnvVar
	Database *Usage // nil = none yet
	Storage  *Usage
	Alert    *Event // the newest event that is one; a changed replica count isn't
	Ran      bool   // some version of it has been running
}

// Views loads the rest of each app, with one query for each kind however many apps there are.
func Views(ctx context.Context, q Q, apps []*App) ([]*AppView, error) {
	views, byID, ids := make([]*AppView, len(apps)), map[int64]*AppView{}, make([]int64, len(apps))
	for i, a := range apps {
		views[i] = &AppView{App: a}
		byID[a.ID], ids[i] = views[i], a.ID
	}
	in, args := In(ids)

	type env struct {
		app int64
		EnvVar
	}
	vars, err := List(ctx, q, func(e *env) []any { return []any{&e.app, &e.Key, &e.Token, &e.Secret} },
		"SELECT app_id, `key`, value_encrypted, is_secret FROM app_env_vars WHERE app_id IN "+in+" ORDER BY `key`", args...)
	if err != nil {
		return nil, err
	}
	for _, e := range vars {
		byID[e.app].Env = append(byID[e.app].Env, e.EnvVar)
	}

	type usage struct {
		app int64
		Usage
	}
	fields := func(u *usage) []any { return []any{&u.app, &u.Size, &u.Over} }
	dbs, err := List(ctx, q, fields, "SELECT app_id, size_bytes, over_quota FROM app_databases WHERE app_id IN "+in, args...)
	if err != nil {
		return nil, err
	}
	for _, u := range dbs {
		byID[u.app].Database = &u.Usage
	}
	buckets, err := List(ctx, q, fields, "SELECT app_id, size_bytes, over_quota FROM app_storage WHERE app_id IN "+in, args...)
	if err != nil {
		return nil, err
	}
	for _, u := range buckets {
		byID[u.app].Storage = &u.Usage
	}

	type event struct {
		app int64
		Event
	}
	events, err := List(ctx, q, func(e *event) []any { return []any{&e.app, &e.ID, &e.At, &e.Dismissed, &e.Kind, &e.Message} },
		"SELECT app_id, id, at, dismissed_at, kind, message FROM app_events WHERE app_id IN "+in+" AND kind != 'scaled' ORDER BY at DESC, id DESC", args...)
	if err != nil {
		return nil, err
	}
	for _, e := range events {
		if v := byID[e.app]; v.Alert == nil {
			v.Alert = &e.Event
		}
	}

	ran, err := List(ctx, q, func(id *int64) []any { return []any{id} }, "SELECT DISTINCT app_id FROM app_image_history WHERE app_id IN "+in, args...)
	if err != nil {
		return nil, err
	}
	for _, id := range ran {
		byID[*id].Ran = true
	}
	return views, nil
}

// alertFor is how long an event stays an app's alert; backoff is the wait before each retry of a failed app.
const alertFor = 24 * time.Hour

var backoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// CurrentAlert is the newest event, unless it was dismissed or is a day old.
func (v *AppView) CurrentAlert() *Event {
	if v.Alert == nil || v.Alert.Dismissed.Valid || time.Since(v.Alert.At.Time) >= alertFor {
		return nil
	}
	return v.Alert
}

// Updating reports that a new version is rolling out while an older one still serves. An app with a volume can't do that:
// the old pod has to let go of the volume first.
func (v *AppView) Updating() bool {
	return (v.Status == "pending" || v.Status == "queued" || v.Status == "deploying") && !v.VolumeGi.Valid && v.Ran
}

// RetryAt is when a failed app is tried again; not valid when it isn't failed or only a change by its owner can help.
func (a *App) RetryAt() Time {
	if a.Status != "error" || !a.Retryable || !a.LastAttempt.Valid {
		return Time{}
	}
	n := min(max(a.ErrorCount, 1), int64(len(backoff)))
	return At(a.LastAttempt.Add(backoff[n-1]))
}

// FailingFor is how long an app has been failing at least: the waits before each retry so far, and the time since the last one.
func (a *App) FailingFor(now time.Time) (d time.Duration, known bool) {
	if a.Status != "error" || !a.LastAttempt.Valid {
		return 0, false
	}
	if a.Retryable && a.ErrorCount > 1 {
		most := int64(len(backoff))
		for _, wait := range backoff[:min(a.ErrorCount-1, most)] {
			d += wait
		}
		d += time.Duration(max(0, min(a.ErrorCount, 1<<20)-1-most)) * backoff[most-1]
	}
	return d + max(0, now.Sub(a.LastAttempt.Time)), true
}

// Requeue is the part of an UPDATE that has the reconciler render the app again.
const Requeue = "status = 'pending', error_count = 0, last_attempt_at = NULL, error_retryable = TRUE"

const restore = Requeue + ", status_detail = NULL, suspended_via = NULL, suspended_at = NULL, suspended_by = NULL, suspended_reason = NULL"

// SuspendApp stops one app on its own, whatever its state. Only RestoreApp brings it back.
func (db *DB) SuspendApp(ctx context.Context, tx *Tx, id int64, by Stop, via string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE apps SET status = 'suspended', status_detail = NULL, suspended_via = ?, suspended_at = ?, "+
		"suspended_by = ?, suspended_reason = ? WHERE id = ?", via, Now(), by.By, by.Reason, id); err != nil {
		return err
	}
	return db.Notify(ctx, tx, id, "app_suspended", "The app was suspended and is not running.")
}

// RestoreApp lifts an app's own suspension.
func RestoreApp(ctx context.Context, q Q, id int64) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET "+restore+" WHERE id = ?", id)
	return err
}

const eventsKept = 20 // for each app

// notices maps an event to the notification its owner can ask for.
var notices = map[string]string{"crashed": "crash", "disk": "crash", "evicted": "crash", "oom": "oom", "rollback": "rollback", "backup_failed": "backup_failed"}

// AddEvent records something that happened to an app, notifies its owner and drops all but the newest events. key makes a
// repeat of the same occurrence fail.
func (db *DB) AddEvent(ctx context.Context, tx *Tx, appID int64, at Time, kind, message, key string) error {
	message = Cut(message, 255)
	if _, err := tx.ExecContext(ctx, "INSERT INTO app_events (app_id, at, kind, message, dedupe_key) VALUES (?, ?, ?, ?, ?)",
		appID, at, kind, message, Cut(key, 160)); err != nil {
		return err
	}
	if n := notices[kind]; n != "" {
		if err := db.Notify(ctx, tx, appID, n, message); err != nil {
			return err
		}
	}
	ids, err := List(ctx, tx, func(id *int64) []any { return []any{id} }, "SELECT id FROM app_events WHERE app_id = ? ORDER BY at DESC, id DESC", appID)
	if err != nil || len(ids) <= eventsKept {
		return err
	}
	old := make([]int64, 0, len(ids)-eventsKept)
	for _, id := range ids[eventsKept:] {
		old = append(old, *id)
	}
	in, args := In(old)
	_, err = tx.ExecContext(ctx, "DELETE FROM app_events WHERE id IN "+in, args...)
	return err
}

// SetReplicas changes how many copies an app runs. A suspended app picks it up when it is restored.
func (db *DB) SetReplicas(ctx context.Context, a *App, n int64) error {
	return db.Tx(ctx, func(tx *Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE apps SET replicas = ? WHERE id = ?", n, a.ID); err != nil {
			return err
		}
		if err := RequeueApp(ctx, tx, a.ID); err != nil || n == a.Replicas {
			return err
		}
		now := Now()
		return db.AddEvent(ctx, tx, a.ID, now, "scaled", fmt.Sprintf("Scaled %d \u2192 %d replicas", a.Replicas, n), fmt.Sprintf("scaled-%d", now.UnixMilli()))
	})
}

// RequeueApp has the reconciler render an app again, unless it is suspended.
func RequeueApp(ctx context.Context, q Q, id int64) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET "+Requeue+" WHERE id = ? AND status != 'suspended'", id)
	return err
}

// EngineHasServer reports whether any database server of this engine exists, full and draining ones included.
func (db *DB) EngineHasServer(ctx context.Context, engine string) (bool, error) {
	n, err := Count(ctx, db, "SELECT COUNT(*) FROM db_servers WHERE engine = ?", engine)
	return n > 0, err
}

// SetOverrides saves what an administrator set for an app and its volume's size. restart has the reconciler apply them,
// unless the app is suspended.
func (db *DB) SetOverrides(ctx context.Context, a *App, restart bool) error {
	return db.Tx(ctx, func(tx *Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE apps SET cpu_request_m = ?, cpu_limit_m = ?, mem_request_mi = ?, mem_limit_mi = ?, ephemeral_limit_mi = ?, "+
			"egress_mbit = ?, db_max_connections = ?, db_quota_mb = ?, storage_quota_mb = ?, image_size_mb = ?, volume_size_gi = ? WHERE id = ?",
			a.CPURequestM, a.CPULimitM, a.MemRequestMi, a.MemLimitMi, a.EphemeralMi, a.EgressMbit, a.DBConnections, a.DBQuotaMB, a.StorageQuotaMB, a.ImageMB,
			a.VolumeGi, a.ID); err != nil || !restart {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE apps SET status_detail = NULL WHERE id = ? AND status != 'suspended'", a.ID); err != nil {
			return err
		}
		return RequeueApp(ctx, tx, a.ID)
	})
}

// CreateApp inserts an app with its env vars, waiting for the reconciler. It sets a.ID.
func (db *DB) CreateApp(ctx context.Context, tx *Tx, a *App, env []EnvVar) (err error) {
	a.ID, err = db.Insert(ctx, tx, "INSERT INTO apps (owner_id, project_id, name, hostname, image, image_digest, image_checked_at, run_as_uid, auto_update, port, "+
		"want_db, db_engine, want_storage, allow_sensitive_paths, health_check_enabled, health_check_path, health_check_timeout_seconds, volume_size_gi, "+
		"volume_mount_path, owner_cpu_limit_m, owner_mem_limit_mi, owner_ephemeral_limit_mi, owner_storage_quota_mb, status, created_at) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)",
		a.OwnerID, a.ProjectID, a.Name, a.Hostname, a.Image, a.Digest, a.ImageCheckedAt, a.RunAs, a.AutoUpdate, a.Port,
		a.WantDB, a.Engine, a.WantStorage, a.SensitivePaths, a.HealthCheck, a.HealthPath, a.HealthTimeout, a.VolumeGi,
		a.VolumeMount, a.OwnerCPUM, a.OwnerMemMi, a.OwnerEphemeralMi, a.OwnerStorageMB, Now())
	if err != nil {
		return err
	}
	return addEnv(ctx, tx, a.ID, env)
}

// SaveApp stores what an app's owner can change. The caller holds the app's lock and read a inside the transaction. restart
// has the reconciler render the app again.
func SaveApp(ctx context.Context, tx *Tx, a *App, restart bool) error {
	if _, err := tx.ExecContext(ctx, "UPDATE apps SET name = ?, image = ?, image_digest = ?, rejected_digest = ?, image_checked_at = ?, image_update_error = ?, "+
		"run_as_uid = ?, auto_update = ?, port = ?, want_db = ?, db_engine = ?, want_storage = ?, allow_sensitive_paths = ?, health_check_enabled = ?, "+
		"health_check_path = ?, health_check_timeout_seconds = ?, volume_size_gi = ?, volume_mount_path = ?, volume_phase = ?, owner_cpu_limit_m = ?, "+
		"owner_mem_limit_mi = ?, owner_ephemeral_limit_mi = ?, owner_storage_quota_mb = ? WHERE id = ?",
		a.Name, a.Image, a.Digest, a.Rejected, a.ImageCheckedAt, a.UpdateError,
		a.RunAs, a.AutoUpdate, a.Port, a.WantDB, a.Engine, a.WantStorage, a.SensitivePaths, a.HealthCheck,
		a.HealthPath, a.HealthTimeout, a.VolumeGi, a.VolumeMount, a.VolumePhase, a.OwnerCPUM,
		a.OwnerMemMi, a.OwnerEphemeralMi, a.OwnerStorageMB, a.ID); err != nil || !restart {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE apps SET status_detail = NULL WHERE id = ? AND status != 'suspended'", a.ID); err != nil {
		return err
	}
	return RequeueApp(ctx, tx, a.ID)
}

// Env lists an app's env vars by name.
func Env(ctx context.Context, q Q, appID int64) ([]*EnvVar, error) {
	return List(ctx, q, func(e *EnvVar) []any { return []any{&e.Key, &e.Token, &e.Secret} },
		"SELECT `key`, value_encrypted, is_secret FROM app_env_vars WHERE app_id = ? ORDER BY `key`", appID)
}

// ReplaceEnv gives an app these env vars and no others.
func ReplaceEnv(ctx context.Context, tx *Tx, appID int64, env []EnvVar) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM app_env_vars WHERE app_id = ?", appID); err != nil {
		return err
	}
	return addEnv(ctx, tx, appID, env)
}

func addEnv(ctx context.Context, tx *Tx, appID int64, env []EnvVar) error {
	for _, e := range env {
		if _, err := tx.ExecContext(ctx, "INSERT INTO app_env_vars (app_id, `key`, value_encrypted, is_secret) VALUES (?, ?, ?, ?)",
			appID, e.Key, e.Token, e.Secret); err != nil {
			return err
		}
	}
	return nil
}
