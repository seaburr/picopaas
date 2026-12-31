package backup

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/store"
)

const mib = 1 << 20

// impossible is why a job can't be started, in words that its app's owner may read. Every other error is one of ours.
type impossible string

func (i impossible) Error() string { return string(i) }

type vars = map[string]string

// job prepares the job of a run. If that can't be done, why says so.
func (e *Engine) job(ctx context.Context, r *store.BackupRun, s *source, b *store.Backups) (j *Job, why string, err error) {
	j = &Job{Name: fmt.Sprintf("bk-%d", r.ID), RunID: r.ID, Namespace: namespace(r), Deadline: e.options().Deadline}
	switch {
	case r.Kind == "package":
		j.Env, err = e.packageVars(ctx, r, s, b)
	case r.Trigger == "export":
		j.Env, err = e.exportVars(ctx, r)
	case r.Trigger == "restore":
		j.Env, err = e.restoreVars(ctx, r, s)
	case r.Trigger == "delete":
		j.Env, err = e.deleteVars(ctx, r, b)
	default:
		j.Env, err = e.backupVars(ctx, r, s, b)
	}
	if err == nil && r.Kind == "volume" && isBackupRun(r) {
		j.Volume, err = e.volume(ctx, s.App)
	}
	if err == nil {
		j.ScratchMiB, err = e.scratch(ctx, r)
	}
	if text, ok := errors.AsType[impossible](err); ok {
		return nil, string(text), nil
	}
	return j, "", err
}

// scratch is how much disk space a job needs besides its program's.
func (e *Engine) scratch(ctx context.Context, r *store.BackupRun) (int64, error) {
	bucket, volume := e.options().BucketMost/mib, e.options().VolumeExportMost/mib
	file := map[string]int64{"db": 256, "bucket": 2*bucket + 64, "volume": volume + 64} // to make a download of each kind
	switch {
	case r.Kind == "package":
		s, err := store.OneBackupSet(ctx, e.DB, r.Set.Int64)
		if err != nil || s == nil {
			return 64, err
		}
		runs, err := packed(ctx, e.DB, s)
		all := int64(64)
		for _, k := range kindsOf(runs) {
			all += file[k]
		}
		return all, err
	case r.Trigger == "export":
		return file[r.Kind], nil
	case r.Kind == "bucket" && (isBackupRun(r) || r.Trigger == "restore"):
		return bucket + 64, nil
	}
	return 0, nil
}

// volume says how a job can read an app's volume.
func (e *Engine) volume(ctx context.Context, a *store.App) (*Volume, error) {
	switch {
	case !e.Config.Work.VolumeBackups:
		return nil, impossible(needsKey)
	case !e.HasVolume(a):
		return nil, impossible("the app has no volume")
	case a.VolumePhase.String != "Bound":
		return nil, impossible("the volume isn't ready yet") // the job would wait for it until its time is up
	}
	v := &Volume{Claim: manifests.Claim(a.ID), User: cmp.Or(a.RunAs.Int64, config.VolumeGroup), BackupPod: manifests.BackupPodFor(e.Limits.Effective(ctx, a))}
	if a.Status != "suspended" {
		v.Beside = manifests.Name(a.ID)
	}
	return v, nil
}

func newPassword() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (e *Engine) repositoryAt(path string) string {
	return "s3:" + e.Config.Work.BackupEndpoint + "/" + e.options().Bucket + "/" + e.options().Folder() + path
}

// repository is how a job gets to a repository. The key is the one for backups, never an app's.
func (e *Engine) repository(path, password string) vars {
	o := e.options()
	return vars{"RESTIC_REPOSITORY": e.repositoryAt(path), "RESTIC_PASSWORD": password, "AWS_ACCESS_KEY_ID": o.KeyID, "AWS_SECRET_ACCESS_KEY": o.Secret,
		"AWS_DEFAULT_REGION": cmp.Or(o.Region, "us-east-1"), "LIMIT_UPLOAD_KIB": strconv.Itoa(o.UploadKiB)}
}

func (e *Engine) ofApp(ctx context.Context, b *store.Backups, kind string, more ...vars) (vars, error) {
	token := b.Password.String
	if token == "" { // stored before any job can use it
		var err error
		if token, err = e.Box.Encrypt(newPassword()); err != nil {
			return nil, err
		}
		if token, err = store.BackupPassword(ctx, e.DB, b.AppID, token); err != nil {
			return nil, err
		}
	}
	password, err := e.Box.Decrypt(token)
	if err != nil {
		return nil, impossible("the stored backup password can't be read (platform key changed)")
	}
	env := e.repository(fmt.Sprintf("apps/%d/%s", b.AppID, kind), password)
	for _, m := range more {
		maps.Copy(env, m)
	}
	return env, nil
}

func (k *keep) vars() vars {
	out := vars{"KEEP_DAILY": strconv.Itoa(k.Daily), "KEEP_WEEKLY": strconv.Itoa(k.Weekly), "KEEP_MONTHLY": strconv.Itoa(k.Monthly)}
	if k.Last > 0 {
		out["KEEP_LAST"] = strconv.Itoa(k.Last)
	}
	return out
}

type keep config.Keep

// database is how a job gets to an app's database: as the app, never as the server's administrator.
func (e *Engine) database(d *store.Database, none string) (vars, error) {
	if d == nil {
		return nil, impossible(none)
	}
	password, err := e.Box.Decrypt(d.Token)
	if err != nil {
		return nil, impossible("the database credentials can't be read (platform key changed)")
	}
	s := &d.Server
	out := vars{"ENGINE": "mysql", "DB_HOST": s.Host, "DB_PORT": strconv.FormatInt(s.Port, 10), "DB_NAME": d.Name, "DB_USER": d.User, "DB_PASSWORD": password}
	if s.Engine == "pg" {
		out["ENGINE"] = "pg"
	}
	if s.CA.String != "" {
		out["DB_CA"] = s.CA.String
	}
	return out, nil
}

func (e *Engine) bucket(b *store.Bucket, none string) (vars, error) {
	if b == nil {
		return nil, impossible(none)
	}
	secret, err := e.Box.Decrypt(b.Token)
	if err != nil {
		return nil, impossible("the storage credentials can't be read (platform key changed)")
	}
	return vars{"SRC_ENDPOINT": b.Endpoint, "SRC_BUCKET": b.Name, "SRC_REGION": cmp.Or(b.Region, "us-east-1"), "SRC_ACCESS_KEY": b.KeyID, "SRC_SECRET_KEY": secret}, nil
}

// data is one of the two, by the kind of a backup.
func (e *Engine) data(s *source, kind, of string) (vars, error) {
	if kind == "bucket" {
		return e.bucket(s.Bucket, of+" has no blob storage")
	}
	return e.database(s.Database, of+" has no database")
}

func (e *Engine) backupVars(ctx context.Context, r *store.BackupRun, s *source, b *store.Backups) (vars, error) {
	rules := keep(e.options().Keep)
	env, err := e.ofApp(ctx, b, r.Kind, rules.vars(), vars{"KEEP_LAST": strconv.Itoa(rules.Last), "MODE": r.Trigger, "KIND": r.Kind})
	if err != nil || r.Trigger == "prune" {
		return env, err
	}
	env["TAG"] = r.Trigger
	if r.Trigger == "purge" {
		return env, nil
	}
	env["MODE"] = "backup"
	if r.Set.Valid { // made before a restore, whose snapshot the retention rules must leave alone until then
		of, err := store.OneBackupRun(ctx, e.DB, "id IN (SELECT source_run_id FROM backup_runs WHERE set_id = ? AND kind = ? AND `trigger` = 'restore')", r.Set, r.Kind)
		if err != nil {
			return nil, err
		}
		if of != nil && of.Snapshot.String != "" {
			env["PROTECT_SNAPSHOT"] = of.Snapshot.String
		}
	}
	if r.Kind == "volume" {
		env["VOLUME_DIR"], env["LIMIT_UPLOAD_KIB"] = volumePath, strconv.Itoa(e.options().VolumeUploadKiB)
		return env, nil
	}
	more, err := e.data(s, r.Kind, "the app")
	maps.Copy(env, more)
	return env, err
}

func (e *Engine) deleteVars(ctx context.Context, r *store.BackupRun, b *store.Backups) (vars, error) {
	src, err := store.OneBackupRun(ctx, e.DB, "id = ? AND app_id = ?", r.Source, r.AppID)
	if err != nil {
		return nil, err
	}
	if src == nil || src.Snapshot.String == "" || b.Purged.Valid {
		return nil, impossible("the backup to delete is gone")
	}
	return e.ofApp(ctx, b, r.Kind, vars{"MODE": "forget", "KIND": r.Kind, "SNAPSHOT": src.Snapshot.String, "TAG": "delete"})
}

// origin is the backup that a run restores or exports, with the settings of the app it is of.
func (e *Engine) origin(ctx context.Context, r *store.BackupRun, gone string) (*store.BackupRun, *store.Backups, error) {
	src, err := store.OneBackupRun(ctx, e.DB, "id = ?", r.Source)
	if err != nil || src == nil {
		return nil, nil, cmp.Or[error](err, impossible(gone))
	}
	b, err := store.BackupsOf(ctx, e.DB, src.AppID)
	if err == nil && (b == nil || b.Purged.Valid || src.Snapshot.String == "") {
		err = impossible(gone)
	}
	return src, b, err
}

// restoreVars checks again what may have changed since the restore was asked for.
func (e *Engine) restoreVars(ctx context.Context, r *store.BackupRun, s *source) (vars, error) {
	src, b, err := e.origin(ctx, r, "the backup to restore is gone")
	if err != nil {
		return nil, err
	}
	if stopped, err := projectStopped(ctx, e.DB, s.App); err != nil {
		return nil, err
	} else if stopped {
		return nil, impossible("the target app's project was suspended after this restore was queued")
	}
	if r.Set.Valid && s.Status == "suspended" {
		return nil, impossible("the app was suspended after this restore was queued")
	}
	if src.AppID == s.ID && s.Status != "suspended" && !r.Set.Valid {
		return nil, impossible("the app is no longer suspended")
	}
	env, err := e.ofApp(ctx, b, src.Kind, vars{"MODE": "restore", "KIND": src.Kind, "SNAPSHOT": src.Snapshot.String, "TAG": "restore"})
	if err != nil {
		return nil, err
	}
	into, err := e.data(s, src.Kind, "the target app")
	maps.Copy(env, into)
	return env, err
}

func projectStopped(ctx context.Context, q store.Q, a *store.App) (bool, error) {
	n, err := store.Count(ctx, q, "SELECT COUNT(*) FROM projects WHERE id = ? AND status = 'suspended'", a.ProjectID)
	return n > 0, err
}

func (e *Engine) exportTo(key string) vars {
	return vars{"TAG": "export", "EXPORT_ENDPOINT": e.Config.Work.BackupEndpoint, "EXPORT_BUCKET": e.options().Bucket, "EXPORT_KEY": key}
}

func (e *Engine) exportVolume() vars {
	return vars{"VOLUME_DIR": volumePath, "MAX_VOLUME_BYTES": strconv.FormatInt(e.options().VolumeExportMost, 10)}
}

const nothingLeft = "the backup to download is gone"

func (e *Engine) exportVars(ctx context.Context, r *store.BackupRun) (vars, error) {
	src, b, err := e.origin(ctx, r, nothingLeft)
	if err == nil && r.Key.String == "" {
		err = impossible(nothingLeft)
	}
	if err != nil {
		return nil, err
	}
	return e.ofApp(ctx, b, src.Kind, e.exportTo(r.Key.String), e.exportVolume(), vars{"MODE": "export", "KIND": src.Kind, "SNAPSHOT": src.Snapshot.String})
}

// packed are the parts of a backup that a download of all of it has.
func packed(ctx context.Context, q store.Q, s *store.BackupSet) ([]*store.BackupRun, error) {
	return store.BackupRuns(ctx, q, "set_id = ? AND "+isBackup+" AND status = 'succeeded' AND snapshot_id IS NOT NULL AND kind IN ('db', 'bucket', 'volume') ORDER BY id", s.ID)
}

// splitImage is the name and the tag of an image, without its digest.
func splitImage(ref string) (name, version string) {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		return ref[:i], ref[i+1:]
	}
	if ref == "" {
		return "", ""
	}
	return ref, "latest"
}

func (e *Engine) packageVars(ctx context.Context, r *store.BackupRun, s *source, b *store.Backups) (vars, error) {
	set, err := store.OneBackupSet(ctx, e.DB, r.Set.Int64)
	if err != nil {
		return nil, err
	}
	if set == nil || b == nil || b.Purged.Valid || r.Key.String == "" {
		return nil, impossible(nothingLeft)
	}
	runs, err := packed(ctx, e.DB, set)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, impossible(nothingLeft)
	}
	list := make([]string, len(runs))
	for i, p := range runs {
		list[i] = p.Kind + "=" + p.Snapshot.String
	}
	name, version := splitImage(set.Image.String)
	env, err := e.ofApp(ctx, b, "", e.exportTo(r.Key.String), e.exportVolume(), vars{"MODE": "package", "REPO_BASE": e.repositoryAt(fmt.Sprintf("apps/%d", r.AppID)),
		"PARTS": strings.Join(list, ","), "APP_NAME": s.Name, "IMAGE_URL": name, "IMAGE_TAG": version, "IMAGE_DIGEST": set.Digest.String,
		"SET_ID": strconv.FormatInt(set.ID, 10), "SET_CREATED_AT": fmt.Sprint(set.CreatedAt.JSON()) + "Z", "PICOPAAS_VERSION": e.options().Version})
	delete(env, "RESTIC_REPOSITORY") // each part has its own
	return env, err
}
