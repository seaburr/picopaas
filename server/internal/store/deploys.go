package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
)

// What the reconciler reads and writes. It works on an app for seconds, while requests go on changing the app. So whatever
// it stores about an app's state only counts if the state is still the one it started from: an edit, a suspension or a
// deletion that came in between wins, and the next pass starts over.

// Deploy is an app with all that a deploy needs.
type Deploy struct {
	*App
	Env      []*EnvVar
	Database *Database // nil = none yet
	Bucket   *Bucket
	Logins   []*RegistryLogin
	Versions []*Version // that it has been running, newest first
}

// DBServer is a server for apps' databases. Token is its administrator's encrypted password.
type DBServer struct {
	ID, Port, Room   int64 // Room is how many databases it may have
	Name, Host, User string
	Token, Engine    string
	CA               sql.NullString
	Flavor, Status   string // active, draining or full: only an active one gets new databases
}

// Database is an app's database. Token is its encrypted password.
type Database struct {
	AppID             int64
	Name, User, Token string
	Size              int64
	Over              bool
	Limit             sql.NullInt64 // the connection limit that was set last
	CreatedAt         Time
	Server            DBServer
}

// Bucket is an app's bucket. Token is its encrypted secret key.
type Bucket struct {
	AppID                  int64
	Name, Endpoint, Region string
	KeyID, Token           string
	Size                   int64
	Over                   bool
	CreatedAt              Time
}

// Version is an image that an app has been running.
type Version struct {
	ID, AppID     int64
	Digest, Image string
	RunAs         sql.NullInt64
	CreatedAt     Time
}

func (v *Version) fields() []any {
	return []any{&v.ID, &v.AppID, &v.Digest, &v.Image, &v.RunAs, &v.CreatedAt}
}

const versionsOf = "SELECT id, app_id, digest, image_ref, run_as_uid, created_at FROM app_image_history WHERE "

const serverCols = "s.id, s.port, s.max_databases, s.name, s.host, s.admin_user, s.admin_password_encrypted, s.engine, s.ca_cert, s.flavor, s.status"

func (s *DBServer) fields() []any {
	return []any{&s.ID, &s.Port, &s.Room, &s.Name, &s.Host, &s.User, &s.Token, &s.Engine, &s.CA, &s.Flavor, &s.Status}
}

// DBServers lists the servers that match a condition on s.
func DBServers(ctx context.Context, q Q, where literal, args ...any) ([]*DBServer, error) {
	return List(ctx, q, (*DBServer).fields, "SELECT "+serverCols+" FROM db_servers s WHERE "+where+" ORDER BY s.id", args...)
}

// RoomiestServer is the active server with the most free places, or nil when all are full.
func RoomiestServer(ctx context.Context, q Q, engine string) (*DBServer, error) {
	const used = "(SELECT COUNT(*) FROM app_databases d WHERE d.db_server_id = s.id)"
	out, err := List(ctx, q, (*DBServer).fields, "SELECT "+serverCols+" FROM db_servers s WHERE s.status = 'active' AND s.engine = ? AND s.max_databases > "+used+
		" ORDER BY s.max_databases - "+used+" DESC, s.id LIMIT 1", engine)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return out[0], nil
}

// Databases lists the databases that match a condition on d.
func Databases(ctx context.Context, q Q, where literal, args ...any) ([]*Database, error) {
	return List(ctx, q, func(d *Database) []any {
		return append([]any{&d.AppID, &d.Name, &d.User, &d.Token, &d.Size, &d.Over, &d.Limit, &d.CreatedAt}, d.Server.fields()...)
	}, "SELECT d.app_id, d.db_name, d.db_user, d.password_encrypted, d.size_bytes, d.over_quota, d.db_conn_limit_applied, d.created_at, "+serverCols+
		" FROM app_databases d JOIN db_servers s ON s.id = d.db_server_id WHERE "+where+" ORDER BY d.id", args...)
}

// Buckets lists the buckets that match a condition.
func Buckets(ctx context.Context, q Q, where literal, args ...any) ([]*Bucket, error) {
	return List(ctx, q, func(b *Bucket) []any {
		return []any{&b.AppID, &b.Name, &b.Endpoint, &b.Region, &b.KeyID, &b.Token, &b.Size, &b.Over, &b.CreatedAt}
	}, "SELECT app_id, bucket, endpoint, region, access_key, secret_key_encrypted, size_bytes, over_quota, created_at FROM app_storage WHERE "+where+" ORDER BY id", args...)
}

// Deploys loads the rest of each app, with one query for each kind however many apps there are.
func Deploys(ctx context.Context, q Q, apps []*App) ([]*Deploy, error) {
	out, byID, ids := make([]*Deploy, len(apps)), map[int64]*Deploy{}, make([]int64, len(apps))
	for i, a := range apps {
		out[i] = &Deploy{App: a}
		byID[a.ID], ids[i] = out[i], a.ID
	}
	in, args := In(ids)
	type env struct {
		app int64
		EnvVar
	}
	vars, err1 := List(ctx, q, func(e *env) []any { return []any{&e.app, &e.Key, &e.Token, &e.Secret} },
		"SELECT app_id, `key`, value_encrypted, is_secret FROM app_env_vars WHERE app_id IN "+in+" ORDER BY `key`", args...)
	dbs, err2 := Databases(ctx, q, "d.app_id IN "+in, args...)
	buckets, err3 := Buckets(ctx, q, "app_id IN "+in, args...)
	versions, err4 := VersionsOf(ctx, q, ids)
	logins, err5 := RegistryLogins(ctx, q, "app_id IN "+in, args...)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return nil, err
	}
	for _, e := range vars {
		byID[e.app].Env = append(byID[e.app].Env, &e.EnvVar)
	}
	for _, d := range dbs {
		byID[d.AppID].Database = d
	}
	for _, b := range buckets {
		byID[b.AppID].Bucket = b
	}
	for _, l := range logins {
		byID[l.AppID].Logins = append(byID[l.AppID].Logins, l)
	}
	for _, v := range versions {
		byID[v.AppID].Versions = append(byID[v.AppID].Versions, v)
	}
	return out, nil
}

// SaveState stores how a deploy stands, if the app is still in the state was. It reports whether it is.
func SaveState(ctx context.Context, q Q, a *App, was string) (bool, error) {
	return one(q.ExecContext(ctx, "UPDATE apps SET status = ?, status_detail = ?, status_reason = ?, deploying_since = ?, rendered_hash = ?, error_count = ?, "+
		"last_attempt_at = ?, error_retryable = ? WHERE id = ? AND status = ? AND deleted_at IS NULL", a.Status, a.Detail, a.Reason, a.DeployingSince, a.Render,
		a.ErrorCount, a.LastAttempt, a.Retryable, a.ID, was))
}

func one(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// FailDeploy is SaveState for an app that failed, and notifies its owner.
func (db *DB) FailDeploy(ctx context.Context, a *App, was string) (ok bool, err error) {
	err = db.Tx(ctx, func(tx *Tx) error {
		if ok, err = SaveState(ctx, tx, a, was); err != nil || !ok {
			return err
		}
		return db.Notify(ctx, tx, a.ID, "deploy_failed", a.Detail.String)
	})
	return ok, err
}

// AddDatabase stores a new database of an app.
func AddDatabase(ctx context.Context, q Q, d *Database) error {
	_, err := q.ExecContext(ctx, "INSERT INTO app_databases (app_id, db_server_id, db_name, db_user, password_encrypted, size_bytes, over_quota, created_at) "+
		"VALUES (?, ?, ?, ?, ?, 0, FALSE, ?)", d.AppID, d.Server.ID, d.Name, d.User, d.Token, Now())
	return err
}

// AddBucket stores a new bucket of an app.
func AddBucket(ctx context.Context, q Q, b *Bucket) error {
	_, err := q.ExecContext(ctx, "INSERT INTO app_storage (app_id, bucket, endpoint, region, access_key, secret_key_encrypted, size_bytes, over_quota, created_at) "+
		"VALUES (?, ?, ?, ?, ?, ?, 0, FALSE, ?)", b.AppID, b.Name, b.Endpoint, b.Region, b.KeyID, b.Token, Now())
	return err
}

// ConnectionsSet notes the connection limit that an app's database user has now.
func ConnectionsSet(ctx context.Context, q Q, appID, limit int64) error {
	_, err := q.ExecContext(ctx, "UPDATE app_databases SET db_conn_limit_applied = ? WHERE app_id = ?", limit, appID)
	return err
}

// VolumeIs notes the state of an app's volume.
func VolumeIs(ctx context.Context, q Q, appID int64, phase sql.NullString) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET volume_phase = ? WHERE id = ?", phase, appID)
	return err
}

const versionsKept = 5

// Running notes that an app runs its current image, so that a later version that fails can be rolled back to it.
func (db *DB) Running(ctx context.Context, d *Deploy) error {
	if !d.Digest.Valid || len(d.Versions) > 0 && d.Versions[0].Digest == d.Digest.String {
		return nil
	}
	err := db.Tx(ctx, func(tx *Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO app_image_history (app_id, digest, image_ref, run_as_uid, created_at) VALUES (?, ?, ?, ?, ?)",
			d.ID, d.Digest, d.Image, d.RunAs, Now()); err != nil {
			return err
		}
		if len(d.Versions) >= versionsKept {
			old := make([]int64, 0, len(d.Versions))
			for _, v := range d.Versions[versionsKept-1:] {
				old = append(old, v.ID)
			}
			in, args := In(old)
			if _, err := tx.ExecContext(ctx, "DELETE FROM app_image_history WHERE id IN "+in, args...); err != nil {
				return err
			}
		}
		return db.Notify(ctx, tx, d.ID, "deploy_succeeded", "The app is running the new version.")
	})
	if err == nil {
		d.Versions = slices.Insert(d.Versions, 0, &Version{AppID: d.ID, Digest: d.Digest.String, Image: d.Image, RunAs: d.RunAs})
	}
	return err
}

// RolledBack is what the owner of an app sees after its new image failed.
const RolledBack = "New image failed to start; rolled back to the previous version."

// RollBack puts an app back on the last version that ran, if its current image never did. ok reports whether it did.
func (db *DB) RollBack(ctx context.Context, d *Deploy, was string) (ok bool, err error) {
	bad := d.Digest.String
	i := slices.IndexFunc(d.Versions, func(v *Version) bool { return v.Digest != bad })
	if was == "suspended" || !d.Digest.Valid || i < 0 || slices.ContainsFunc(d.Versions, func(v *Version) bool { return v.Digest == bad }) {
		return false, nil
	}
	good := d.Versions[i]
	err = db.Tx(ctx, func(tx *Tx) error {
		if ok, err = one(tx.ExecContext(ctx, "UPDATE apps SET image = ?, image_digest = ?, run_as_uid = ?, rejected_digest = ?, "+Requeue+", status_reason = NULL, "+
			"deploying_since = NULL, rendered_hash = ?, status_detail = ?, image_update_error_dismissed = (image_update_error_dismissed AND COALESCE(image_update_error, '') = ?), "+
			"image_update_error = ? WHERE id = ? AND status = ? AND image_digest = ? AND deleted_at IS NULL", good.Image, good.Digest, good.RunAs, bad, d.Render,
			RolledBack, RolledBack, RolledBack, d.ID, was, bad)); err != nil || !ok {
			return err
		}
		now := Now()
		return db.AddEvent(ctx, tx, d.ID, now, "rollback", RolledBack, "rollback:"+bad+":"+now.Format("2006-01-02T15:04:05.000000"))
	})
	if ok && err == nil {
		d.Status = "pending" // what failed must not be taken for a version that ran
		db.Audit(ctx, nil, "system", "app.auto_rollback", "app", d.ID, Cut(bad, 19)+" -> "+Cut(good.Digest, 19))
	}
	return ok, err
}

// Gone ends the deletion of an app whose resources no longer exist. Only now may another app have its domain or subdomain:
// until then the cluster still had rules for them.
func Gone(ctx context.Context, q Q, appID int64) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET status = 'deleted', status_detail = NULL, platform_subdomain = NULL, custom_domain = NULL, custom_domain_token = NULL, "+
		"custom_domain_status = NULL, custom_domain_error = NULL, custom_domain_verified_at = NULL WHERE id = ? AND deleted_at IS NOT NULL", appID)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, "DELETE FROM app_registry_logins WHERE app_id = ?", appID); err != nil {
		return err
	}
	// the code and the uploads of a Kaisen build that was deleted before its app
	const left = " WHERE build_id IN (SELECT id FROM kaisen_builds WHERE app_id = ? AND deleted_at IS NOT NULL)"
	if _, err := q.ExecContext(ctx, "DELETE FROM kaisen_bundles"+left, appID); err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, "DELETE FROM kaisen_assets"+left, appID)
	return err
}

// ForgetDatabase and ForgetBucket remove what is stored about a resource that no longer exists.
func ForgetDatabase(ctx context.Context, q Q, appID int64) error {
	_, err := q.ExecContext(ctx, "DELETE FROM app_databases WHERE app_id = ?", appID)
	return err
}

func ForgetBucket(ctx context.Context, q Q, appID int64) error {
	_, err := q.ExecContext(ctx, "DELETE FROM app_storage WHERE app_id = ?", appID)
	return err
}

// Happened is an event of an app as its pods tell it.
type Happened struct {
	At                 Time
	Kind, Message, Key string
}

// AddEvents records the events that aren't known yet, oldest first. have are the keys and times of the app's events. One
// that is older than all of a full list would only be dropped again.
func (db *DB) AddEvents(ctx context.Context, appID int64, have map[string]Time, found []Happened) error {
	var oldest Time
	for _, at := range have {
		if !oldest.Valid || at.Before(oldest.Time) {
			oldest = at
		}
	}
	full := len(have) >= eventsKept
	found = slices.DeleteFunc(found, func(h Happened) bool {
		_, known := have[Cut(h.Key, 160)]
		return known || full && !h.At.After(oldest.Time)
	})
	if len(found) == 0 {
		return nil
	}
	slices.SortStableFunc(found, func(a, b Happened) int { return a.At.Compare(b.At.Time) })
	return db.Tx(ctx, func(tx *Tx) error {
		for i, h := range found {
			if slices.ContainsFunc(found[:i], func(o Happened) bool { return Cut(o.Key, 160) == Cut(h.Key, 160) }) {
				continue
			}
			if err := db.AddEvent(ctx, tx, appID, h.At, h.Kind, h.Message, h.Key); err != nil {
				return err
			}
		}
		return nil
	})
}

// EventKeys returns the keys and times of the apps' events.
func EventKeys(ctx context.Context, q Q, apps []int64) (map[int64]map[string]Time, error) {
	type row struct {
		app int64
		key string
		at  Time
	}
	in, args := In(apps)
	rows, err := List(ctx, q, func(r *row) []any { return []any{&r.app, &r.key, &r.at} }, "SELECT app_id, dedupe_key, at FROM app_events WHERE app_id IN "+in, args...)
	out := map[int64]map[string]Time{}
	for _, r := range rows {
		if out[r.app] == nil {
			out[r.app] = map[string]Time{}
		}
		out[r.app][r.key] = r.at
	}
	return out, err
}

// WithJobs returns the apps that need room for a job's pod: they have a scheduled job or a run that hasn't ended (K228).
func WithJobs(ctx context.Context, q Q) (map[int64]bool, error) {
	ids, err := List(ctx, q, func(id *int64) []any { return []any{id} }, "SELECT app_id FROM app_jobs WHERE enabled = TRUE AND pending_delete = FALSE "+
		"UNION SELECT app_id FROM app_runs WHERE active_slot IS NOT NULL")
	out := map[int64]bool{}
	for _, id := range ids {
		out[*id] = true
	}
	return out, err
}

// DatabaseMeasured stores the size of an app's database. restart is a new nonce when the app has to be restarted, or "".
func (db *DB) DatabaseMeasured(ctx context.Context, d *Database, size int64, over bool, restart string) error {
	return db.Tx(ctx, func(tx *Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE app_databases SET size_bytes = ?, over_quota = ? WHERE app_id = ?", size, over, d.AppID); err != nil {
			return err
		}
		if over && !d.Over {
			if err := db.Notify(ctx, tx, d.AppID, "quota_exceeded", "The database reached its size limit and is read-only."); err != nil {
				return err
			}
		}
		if restart == "" {
			return nil
		}
		_, err := tx.ExecContext(ctx, "UPDATE apps SET restart_nonce = ?, "+Requeue+" WHERE id = ? AND status NOT IN ('suspended', 'pending')", restart, d.AppID)
		return err
	})
}

// BucketMeasured stores the size of an app's bucket. key is set when the app got another one, which it has to be deployed with.
func (db *DB) BucketMeasured(ctx context.Context, b *Bucket, size int64, over bool, key *Bucket) error {
	return db.Tx(ctx, func(tx *Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE app_storage SET size_bytes = ?, over_quota = ? WHERE app_id = ?", size, over, b.AppID); err != nil {
			return err
		}
		if over && !b.Over {
			if err := db.Notify(ctx, tx, b.AppID, "quota_exceeded", "The storage bucket reached its size limit and is read-only."); err != nil {
				return err
			}
		}
		if key == nil {
			return nil
		}
		if err := setKey(ctx, tx, key, b.KeyID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE apps SET status = 'pending' WHERE id = ? AND status NOT IN ('suspended', 'error')", b.AppID)
		return err
	})
}

var errKeyChanged = errors.New("the bucket's key was changed at the same time")

// setKey stores another key if the stored one is still was. Else the last one to write would bring back the rights of a key
// that was just replaced.
func setKey(ctx context.Context, tx *Tx, b *Bucket, was string) error {
	ok, err := one(tx.ExecContext(ctx, "UPDATE app_storage SET access_key = ?, secret_key_encrypted = ? WHERE app_id = ? AND access_key = ?", b.KeyID, b.Token, b.AppID, was))
	if err == nil && !ok {
		err = errKeyChanged
	}
	return err
}

// NewKey stores another key of an app's bucket in place of was, and has the app deployed with it.
func (db *DB) NewKey(ctx context.Context, b *Bucket, was string) error {
	return db.Tx(ctx, func(tx *Tx) error {
		if err := setKey(ctx, tx, b, was); err != nil {
			return err
		}
		return RequeueApp(ctx, tx, b.AppID)
	})
}

// SetPassword stores another password of an app's database if the stored one is still was.
func SetPassword(ctx context.Context, q Q, appID int64, token, was string) (bool, error) {
	return one(q.ExecContext(ctx, "UPDATE app_databases SET password_encrypted = ?, db_conn_limit_applied = NULL WHERE app_id = ? AND password_encrypted = ?", token, appID, was))
}

// ImageSeen stores what a look at an app's image tag found, unless the app has another image by now. restart has it deployed.
func ImageSeen(ctx context.Context, q Q, a *App, was string, restart bool) (bool, error) {
	ok, err := one(q.ExecContext(ctx, "UPDATE apps SET image_digest = ?, rejected_digest = ?, run_as_uid = ?, image_checked_at = ?, image_update_error = ?, "+
		"image_update_error_dismissed = ? WHERE id = ? AND image = ? AND COALESCE(image_digest, '') = ? AND deleted_at IS NULL", a.Digest, a.Rejected, a.RunAs, Now(),
		a.UpdateError, a.UpdateErrorDismissed, a.ID, a.Image, was))
	if err != nil || !ok || !restart {
		return ok, err
	}
	_, err = q.ExecContext(ctx, "UPDATE apps SET "+Requeue+", status_detail = NULL, status_reason = NULL WHERE id = ? AND status != 'suspended'", a.ID)
	return ok, err
}

const purgeBatch = 5000

// PurgeAudit deletes the audit rows from before a time and says so in the log.
func (db *DB) PurgeAudit(ctx context.Context, before Time) (total int, err error) {
	for {
		ids, err := List(ctx, db, func(id *int64) []any { return []any{id} }, "SELECT id FROM audit_log WHERE at < ? ORDER BY id LIMIT ?", before, purgeBatch)
		if err != nil {
			return total, err
		}
		if len(ids) == 0 {
			break
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM audit_log WHERE at < ? AND id <= ?", before, *ids[len(ids)-1]); err != nil {
			return total, err
		}
		total += len(ids)
	}
	if total > 0 {
		db.Audit(ctx, nil, "system", "audit.purge", "audit", nil, "cutoff="+before.Format("2006-01-02T15:04:05.000000")+" rows="+strconv.Itoa(total))
	}
	return total, nil
}
