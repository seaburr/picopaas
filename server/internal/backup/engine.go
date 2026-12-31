package backup

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	finalMost       = 2 * time.Hour     // the last backup of a deleted app doesn't hold up the deletion for longer
	slack           = 120 * time.Second // after its time is up, for the cluster to say that a job has ended
	sweepExports    = 5 * time.Minute   // at most this often
	day             = 24 * time.Hour
	tenantSweep     = 30 * 24 * time.Hour // how long after a volume backup its namespace is still looked at
	tooLong         = "the backup took too long and was stopped"
	interrupted     = "interrupted (platform restart or job lost)"
	notStarted      = "the backup job could not be started"
	platformFull    = "Backup storage for the platform is full; new scheduled backups are paused until an administrator frees space."
	snapshotGone    = "snapshot not found" // the job's text for a snapshot that the retention rules removed
	retentionFailed = "retention cleanup failed"
)

const (
	// LockedText is what an owner reads after an administrator turned an app's backups off.
	LockedText = lockedText + " Existing backups are kept."
	lockedText = "Backups for this app were disabled by a platform admin."
	// NeedsKey is why volumes aren't backed up, when they aren't.
	NeedsKey = "Volume backups need a bucket-scoped backup key; ask the admin."
)

const (
	isBackup = "`trigger` IN ('scheduled', 'manual', 'final')"
	isActive = "status IN ('queued', 'running')"
)

// Backup reports whether a run makes a backup.
func isBackupRun(r *store.BackupRun) bool {
	return r.Trigger == "scheduled" || r.Trigger == "manual" || r.Trigger == "final"
}

func active(status string) bool { return status == "queued" || status == "running" }

var labels = map[string]string{"db": "database", "volume": "volume", "bucket": "blob storage"}

func label(kind string) string { return cmp.Or(labels[kind], kind) }

// Engine makes, restores and removes backups.
type Engine struct {
	DB       *store.DB
	Config   *config.Config
	Settings *settings.Settings
	Limits   *resources.Rules
	Box      *fernet.Box
	Runner   Runner

	mu    sync.Mutex
	swept time.Time // when the exports were
}

func (e *Engine) options() *config.Backup { return &e.Config.Work.Backup }

func (e *Engine) audit(ctx context.Context, action string, app int64, format string, args ...any) {
	e.DB.Audit(ctx, nil, "system", action, "app", app, fmt.Sprintf(format, args...))
}

// source is an app with where its data is.
type source struct {
	*store.App
	Database *store.Database // nil = none
	Bucket   *store.Bucket
}

func (e *Engine) sources(ctx context.Context, q store.Q, apps ...*store.App) ([]*source, error) {
	out, ids := make([]*source, len(apps)), make([]int64, len(apps))
	for i, a := range apps {
		out[i], ids[i] = &source{App: a}, a.ID
	}
	in, args := store.In(ids)
	dbs, err1 := store.Databases(ctx, q, "d.app_id IN "+in, args...)
	buckets, err2 := store.Buckets(ctx, q, "app_id IN "+in, args...)
	for _, s := range out {
		if i := slices.IndexFunc(dbs, func(d *store.Database) bool { return d.AppID == s.ID }); i >= 0 {
			s.Database = dbs[i]
		}
		if i := slices.IndexFunc(buckets, func(b *store.Bucket) bool { return b.AppID == s.ID }); i >= 0 {
			s.Bucket = buckets[i]
		}
	}
	return out, errors.Join(err1, err2)
}

func (e *Engine) source(ctx context.Context, q store.Q, id int64) (*source, error) {
	apps, err := store.AnyApps(ctx, q, "id = ?", id)
	if err != nil || len(apps) == 0 {
		return nil, err
	}
	all, err := e.sources(ctx, q, apps...)
	if err != nil {
		return nil, err
	}
	return all[0], nil
}

// HasVolume reports whether an app has a volume, whether or not that can be backed up.
func (e *Engine) HasVolume(a *store.App) bool { return e.Config.VolumesEnabled && a.VolumeGi.Int64 > 0 }

// kinds are the parts of an app's data that can be backed up now.
func (e *Engine) kinds(s *source) (out []string) {
	if s.Database != nil {
		out = append(out, "db")
	}
	if s.Bucket != nil {
		out = append(out, "bucket")
	}
	if e.HasVolume(s.App) && e.Config.Work.VolumeBackups {
		out = append(out, "volume")
	}
	return out
}

// OnByDefault reports whether an app gets scheduled backups without anyone asking for them.
func (e *Engine) OnByDefault(ctx context.Context, a *store.App) bool {
	return e.Settings.Bool(ctx, "backups_enabled_default") && (a.WantDB || a.WantStorage || a.VolumeGi.Int64 != 0)
}

// Most is how much all backups of an app may take.
func (e *Engine) Most(ctx context.Context, b *store.Backups) int64 {
	if b != nil && b.Most.Int64 != 0 {
		return b.Most.Int64
	}
	return int64(e.Settings.Int(ctx, "backup_max_bytes_per_app"))
}

// Total is how much the backups of all apps may take.
func (e *Engine) Total(ctx context.Context) int64 {
	return int64(e.Settings.Int(ctx, "backup_max_bytes_total"))
}

func megabytes(n int64) string {
	if n < 1<<30 {
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

func (e *Engine) fullText(ctx context.Context, b *store.Backups) string {
	return fmt.Sprintf("Backup storage for this app is full (%s of %s).", megabytes(b.Size()), megabytes(e.Most(ctx, b)))
}

// Next is when the next backup is due: at the platform's hour, with each app at a minute of its own.
func (e *Engine) Next(app int64, after time.Time, schedule string) store.Time {
	if schedule == "off" {
		return store.Time{}
	}
	after = after.UTC()
	slot := time.Date(after.Year(), after.Month(), after.Day(), (e.options().Hour%24+24)%24, int(app*7%60), 0, 0, time.UTC)
	if !slot.After(after) {
		slot = slot.AddDate(0, 0, 1)
	}
	if schedule == "weekly" {
		slot = slot.AddDate(0, 0, 6)
	}
	return store.At(slot)
}

// busy is the run that an app's next backup has to wait for, or nil. A download is none.
func busy(ctx context.Context, q store.Q, app int64) (*store.BackupRun, error) {
	return store.OneBackupRun(ctx, q, "app_id = ? AND "+isActive+" AND `trigger` != 'export' ORDER BY id", app)
}

// queueSet queues one backup: a run for each part of the app's data.
func (e *Engine) queueSet(ctx context.Context, tx *store.Tx, a *store.App, kinds []string, trigger string, now store.Time) (*store.BackupSet, []*store.BackupRun, error) {
	s := &store.BackupSet{AppID: a.ID, Trigger: trigger, CreatedAt: now, Image: text(store.Cut(a.Image, 512)), Digest: a.Digest}
	if err := e.DB.AddBackupSet(ctx, tx, s); err != nil {
		return nil, nil, err
	}
	var runs []*store.BackupRun
	for _, k := range kinds {
		r := &store.BackupRun{AppID: a.ID, Kind: k, Trigger: trigger, CreatedAt: now, Set: number(s.ID)}
		if err := e.DB.AddBackupRun(ctx, tx, r); err != nil {
			return nil, nil, err
		}
		runs = append(runs, r)
	}
	return s, runs, nil
}

func text(s string) sql.NullString                  { return sql.NullString{String: s, Valid: s != ""} }
func number(n int64) sql.NullInt64                  { return sql.NullInt64{Int64: n, Valid: true} }
func plus(t store.Time, d time.Duration) store.Time { return store.At(t.Add(d)) }

// Tick does everything about backups that is due. One process at a time may call it.
func (e *Engine) Tick(ctx context.Context, now time.Time) error {
	if !e.Config.Work.Backups {
		return nil
	}
	ctx, at := e.Settings.Hold(ctx), store.At(now)
	logged("letting the jobs reach the bucket", e.Runner.AllowStore(ctx))
	if err := e.poll(ctx, at); err != nil {
		return fmt.Errorf("looking at the jobs: %w", err)
	}
	e.sweepSecrets(ctx, at)
	logged("removing old exports", e.sweepExports(ctx, at))
	logged("the retention rules", e.retain(ctx, at))
	for _, step := range []struct {
		name string
		run  func(context.Context, store.Time) error
	}{{"scheduling", e.schedule}, {"removing the backups of deleted apps", e.purge}, {"starting jobs", e.start}} {
		if err := step.run(ctx, at); err != nil {
			return fmt.Errorf("%s: %w", step.name, err)
		}
	}
	logged("measuring volumes", e.measure(ctx, at))
	logged("backing up the platform's database", e.platformTick(ctx, at))
	return nil
}

// namespace is where a run's job is: with the app if it reads the app's volume.
func namespace(r *store.BackupRun) string {
	if r.Kind == "volume" && isBackupRun(r) {
		return manifests.Name(r.AppID)
	}
	return Namespace
}

func running(ctx context.Context, q store.Q) ([]*store.BackupRun, error) {
	return store.BackupRuns(ctx, q, "status = 'running' ORDER BY id")
}

// poll stores how jobs have ended.
func (e *Engine) poll(ctx context.Context, now store.Time) error {
	runs, err := running(ctx, e.DB)
	if err != nil {
		return err
	}
	for _, r := range runs {
		s, err := e.Runner.Status(ctx, namespace(r), r.Job.String)
		if err != nil { // the next tick asks again
			logged("asking for a job", err, "run", r.ID)
			continue
		}
		late := r.StartedAt.Valid && now.Sub(r.StartedAt.Time) > e.options().Deadline+slack
		if o, over := outcomeOf(s, late); over {
			if err := e.finish(ctx, r, now, o); err != nil {
				return err
			}
		}
	}
	return nil
}

// outcomeOf is what a job's state means for its run. late is for a job that should have been stopped by now.
func outcomeOf(s Ended, late bool) (o outcome, over bool) {
	switch {
	case s.State == "succeeded":
		return outcome{ok: true, result: s.Result}, true
	case s.State == "failed":
		return outcome{err: s.Error}, true
	case s.State == "missing":
		return outcome{err: interrupted}, true
	case late:
		return outcome{err: tooLong}, true
	}
	return o, false
}

// activeJobs are the names of all jobs that belong to something.
func (e *Engine) activeJobs(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	runs, err1 := running(ctx, e.DB)
	for _, r := range runs {
		out[r.Job.String] = true
	}
	measuring, err2 := store.Measurements(ctx, e.DB)
	for _, m := range measuring {
		out[m.Job] = true
	}
	platform, err3 := store.PlatformBackups(ctx, e.DB, "status = 'running'")
	for _, r := range platform {
		out[r.Job.String] = true
	}
	delete(out, "")
	return out, errors.Join(err1, err2, err3)
}

// tenants are the namespaces of apps that may have something of a volume backup in them.
func (e *Engine) tenants(ctx context.Context, now store.Time) (out []string, err error) {
	since := plus(now, -tenantSweep)
	apps, err := store.Apps(ctx, e.DB, "(volume_stat_at >= ? OR id IN (SELECT app_id FROM backup_runs WHERE kind = 'volume' AND "+isBackup+" AND created_at >= ?)) ORDER BY id", since, since)
	for _, a := range apps {
		out = append(out, manifests.Name(a.ID))
	}
	return out, err
}

func (e *Engine) sweepSecrets(ctx context.Context, now store.Time) {
	names, err1 := e.activeJobs(ctx)
	tenants, err2 := e.tenants(ctx, now)
	if err := errors.Join(err1, err2); err != nil {
		logged("looking for old Secrets", err)
		return
	}
	for _, ns := range append([]string{Namespace}, tenants...) {
		n, err := e.Runner.SweepSecrets(ctx, ns, names)
		logged("deleting old Secrets", err, "namespace", ns)
		if n > 0 {
			slog.Warn("backups: deleted Secrets that jobs left behind", "namespace", ns, "count", n)
		}
	}
}

func (e *Engine) sweepExports(ctx context.Context, now store.Time) error {
	e.mu.Lock()
	wait := now.Sub(e.swept) < sweepExports
	if !wait {
		e.swept = now.Time
	}
	e.mu.Unlock()
	if wait {
		return nil
	}
	gone, err := e.Runner.SweepExports(ctx, e.options().ExportFor)
	if err != nil {
		return err
	}
	return e.exportsGone(ctx, gone)
}

// exportsGone notes in the audit log that exports don't exist anymore.
func (e *Engine) exportsGone(ctx context.Context, keys []string) error {
	for some := range slices.Chunk(keys, 500) {
		in, args := store.In(some)
		runs, err := store.BackupRuns(ctx, e.DB, "`trigger` = 'export' AND export_key IN "+in+" ORDER BY id", args...)
		if err != nil {
			return err
		}
		for _, r := range runs {
			e.audit(ctx, "backup.export_deleted", r.AppID, "export=%d run=%s%s reason=expired", r.ID, id(r.Source), tag(r))
		}
	}
	return nil
}

// id writes a number as Python does.
func id(n sql.NullInt64) string {
	if !n.Valid {
		return "None"
	}
	return fmt.Sprint(n.Int64)
}

func tag(r *store.BackupRun) string {
	if r.Set.Int64 == 0 {
		return ""
	}
	return fmt.Sprintf(" set=%d", r.Set.Int64)
}

// schedule queues the backups that are due.
func (e *Engine) schedule(ctx context.Context, now store.Time) error {
	if e.Settings.Bool(ctx, "backups_enabled_default") {
		apps, err := store.Apps(ctx, e.DB, "id NOT IN (SELECT app_id FROM app_backup_config) ORDER BY id")
		if err != nil {
			return err
		}
		all, err := e.sources(ctx, e.DB, apps...)
		if err != nil {
			return err
		}
		for _, s := range all {
			if e.OnByDefault(ctx, s.App) && len(e.kinds(s)) > 0 {
				if err := e.DB.EnsureBackups(ctx, s.ID, true, now); err != nil {
					return err
				}
			}
		}
	}
	const isDue = "c.enabled = TRUE AND c.admin_disabled = FALSE AND c.schedule != 'off' AND c.next_backup_at <= ?"
	due, err := store.BackupsWhere(ctx, e.DB, "a.deleted_at IS NULL AND "+isDue+" ORDER BY c.app_id", now)
	if err != nil || len(due) == 0 {
		return err
	}
	all, err := store.AllBackupBytes(ctx, e.DB)
	if err != nil {
		return err
	}
	full := all >= e.Total(ctx)
	for _, c := range due {
		s, err := e.source(ctx, e.DB, c.AppID)
		if err != nil {
			return err
		}
		kinds, why := e.kinds(s), ""
		if len(kinds) == 0 {
			continue
		}
		var set *store.BackupSet
		var runs []*store.BackupRun
		if err := e.DB.HoldBackups(ctx, c.AppID, func(tx *store.Tx, b *store.Backups) error {
			if b == nil || !b.Enabled || b.Locked || b.Schedule == "off" || !b.Next.Valid || b.Next.After(now.Time) { // changed since
				return nil
			}
			if r, err := busy(ctx, tx, c.AppID); r != nil || err != nil {
				return err
			}
			if full {
				why = platformFull
			} else if b.Size() >= e.Most(ctx, b) {
				why = e.fullText(ctx, b)
			}
			if set, runs, err = e.queueSet(ctx, tx, s.App, kinds, "scheduled", now); err != nil {
				return err
			}
			return store.NextBackup(ctx, tx, c.AppID, e.Next(c.AppID, now.Time, b.Schedule))
		}); err != nil {
			return err
		}
		switch {
		case set == nil:
		case why != "": // not made, but its owner and the administrators can see why
			for _, r := range runs {
				if err := e.finish(ctx, r, now, outcome{err: why}); err != nil {
					return err
				}
			}
		default:
			e.audit(ctx, "backup.create", c.AppID, "trigger=scheduled set=%d kinds=%s", set.ID, strings.Join(kinds, ","))
		}
	}
	return nil
}

// Status is how a backup is doing: running, succeeded, partial, failed, deleting or deleted. runs are its parts.
func Status(s *store.BackupSet, runs []*store.BackupRun) string {
	if s.Deletion.String == "deleted" || len(runs) == 0 {
		return "deleted"
	}
	is := func(status string) bool {
		return slices.ContainsFunc(runs, func(r *store.BackupRun) bool { return r.Status == status })
	}
	good := 0
	for _, r := range runs {
		if r.Status == "succeeded" {
			good++
		}
	}
	switch {
	case s.Deletion.String == "deleting" || is("deleting"):
		return "deleting"
	case is("queued") || is("running"):
		return "running"
	case good == len(runs):
		return "succeeded"
	case good > 0:
		return "partial"
	}
	return "failed"
}

const isPart = isBackup + " AND status != 'deleted'"

// parts are the runs of each of these backups.
func parts(ctx context.Context, q store.Q, sets ...*store.BackupSet) (map[int64][]*store.BackupRun, error) {
	ids := make([]int64, len(sets))
	for i, s := range sets {
		ids[i] = s.ID
	}
	in, args := store.In(ids)
	runs, err := store.BackupRuns(ctx, q, "set_id IN "+in+" AND "+isPart+" ORDER BY id", args...)
	out := map[int64][]*store.BackupRun{}
	for _, r := range runs {
		out[r.Set.Int64] = append(out[r.Set.Int64], r)
	}
	return out, err
}

// expendable are an app's backups in the order in which they make room for new ones: first those that aren't whole, then the
// others, but never the newest good one.
func expendable(ctx context.Context, q store.Q, app int64) (out []*store.BackupSet, err error) {
	sets, err := store.BackupSets(ctx, q, "app_id = ? AND delete_status IS NULL ORDER BY created_at, id", app)
	if err != nil {
		return nil, err
	}
	of, err := parts(ctx, q, sets...)
	var good []*store.BackupSet
	for _, s := range sets {
		switch Status(s, of[s.ID]) {
		case "failed", "partial":
			out = append(out, s)
		case "succeeded":
			good = append(good, s)
		}
	}
	return append(out, good[:max(0, len(good)-1)]...), err
}

// retain deletes the oldest backups of apps that have too many, or that take too much space.
func (e *Engine) retain(ctx context.Context, now store.Time) error {
	most := e.Settings.Int(ctx, "backup_max_held_per_app")
	all, err := store.BackupsWhere(ctx, e.DB, "a.deleted_at IS NULL AND c.purged_at IS NULL ORDER BY c.app_id")
	if err != nil {
		return err
	}
	ids := make([]int64, len(all))
	for i, b := range all {
		ids[i] = b.AppID
	}
	held, err := store.CountBy(ctx, e.DB, "SELECT app_id, COUNT(*) FROM backup_sets WHERE delete_status IS NULL AND app_id IN (%) GROUP BY app_id", ids)
	if err != nil {
		return err
	}
	for _, b := range all {
		over, why := held[b.AppID]-most, "max_held"
		if over <= 0 {
			why = "storage_full"
			if b.Size() < e.Most(ctx, b) {
				continue
			}
		}
		if r, err := busy(ctx, e.DB, b.AppID); err != nil {
			return err
		} else if r != nil {
			continue
		}
		_, err := e.rollOff(ctx, b.AppID, max(over, 1), why, now)
		logged("removing the oldest backup of an app", err, "app", b.AppID)
	}
	return nil
}

// rollOff deletes up to a number of an app's backups and says how many. It stops after one that needs a job, because then the repository is busy.
func (e *Engine) rollOff(ctx context.Context, app int64, want int, why string, now store.Time) (done int, err error) {
	sets, err := expendable(ctx, e.DB, app)
	if err != nil {
		return 0, err
	}
	for _, s := range sets {
		if done >= want {
			break
		}
		runs, _, err := e.DeleteSet(ctx, app, s.ID, now)
		if _, refused := errors.AsType[*Refusal](err); refused {
			continue
		} else if err != nil {
			return done, err
		}
		done++
		ids := make([]string, len(runs))
		for i, r := range runs {
			ids[i] = fmt.Sprint(r.ID)
		}
		e.audit(ctx, "backup.rolled_off", app, "set=%d reason=%s runs=%s", s.ID, why, cmp.Or(strings.Join(ids, ","), "-"))
		if len(runs) > 0 {
			break
		}
	}
	return done, nil
}

// purge removes the repositories of apps that were deleted some time ago.
func (e *Engine) purge(ctx context.Context, now store.Time) error {
	// Deleted while backups were off, or before their repositories were kept: they need a date too.
	undated, err := store.BackupsWhere(ctx, e.DB, "a.deleted_at IS NOT NULL AND c.purged_at IS NULL AND c.deleted_retention_until IS NULL ORDER BY c.app_id")
	if err != nil {
		return err
	}
	for _, b := range undated {
		if !b.Succeeded.Valid && b.Size() <= 0 {
			continue
		}
		a, err := e.source(ctx, e.DB, b.AppID)
		if err != nil {
			return err
		}
		if err := e.keepUntil(ctx, b.AppID, plus(a.DeletedAt, e.options().KeepDeleted)); err != nil {
			return err
		}
	}
	due, err := store.BackupsWhere(ctx, e.DB, "c.purged_at IS NULL AND c.deleted_retention_until <= ? ORDER BY c.app_id", now)
	if err != nil {
		return err
	}
	for _, b := range due {
		if err := e.DB.HoldBackups(ctx, b.AppID, func(tx *store.Tx, b *store.Backups) error {
			if r, err := busy(ctx, tx, b.AppID); r != nil || err != nil {
				return err
			}
			some := false
			for _, k := range []string{"db", "volume", "bucket"} {
				if p := part(b, k); p.Bytes > 0 || p.Status.String == "succeeded" {
					some = true
					if err := e.DB.AddBackupRun(ctx, tx, &store.BackupRun{AppID: b.AppID, Kind: k, Trigger: "purge", CreatedAt: now}); err != nil {
						return err
					}
				}
			}
			if some {
				return nil
			}
			b.Purged = now
			return store.SaveBackups(ctx, tx, b)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) keepUntil(ctx context.Context, app int64, until store.Time) error {
	done := false
	err := e.DB.HoldBackups(ctx, app, func(tx *store.Tx, b *store.Backups) error {
		if b == nil || b.KeptUntil.Valid || !b.Succeeded.Valid && b.Size() <= 0 {
			return nil
		}
		b.KeptUntil, done = until, true
		return store.SaveBackups(ctx, tx, b)
	})
	if done && err == nil {
		e.audit(ctx, "backup.retained", app, "repos kept until %s", until.Format(time.DateOnly))
	}
	return err
}

// part is what the settings know about one part of an app's data.
func part(b *store.Backups, kind string) *store.PartBackup {
	switch kind {
	case "db":
		return &b.Database
	case "bucket":
		return &b.Bucket
	}
	return &b.Volume
}

// Final makes the backup that a deleted app's data gets before it goes, and reports whether that is over, well or not. The
// repositories are kept for some time.
func (e *Engine) Final(ctx context.Context, d *store.Deploy, now time.Time) (bool, error) {
	ctx, at := e.Settings.Hold(ctx), store.At(now)
	s := &source{App: d.App, Database: d.Database, Bucket: d.Bucket}
	kinds := e.kinds(s)
	if !e.Config.Work.Backups || len(kinds) == 0 {
		return true, nil
	}
	var set *store.BackupSet
	var runs []*store.BackupRun
	skip, enabled := false, false
	if err := e.DB.WithBackups(ctx, d.ID, e.OnByDefault(ctx, d.App), at, func(tx *store.Tx, b *store.Backups) (err error) {
		if skip, enabled = b.Purged.Valid, b.Enabled; skip || !enabled {
			return nil
		}
		if runs, err = store.BackupRuns(ctx, tx, "app_id = ? AND `trigger` = 'final' ORDER BY id", d.ID); err != nil || len(runs) > 0 {
			return err
		}
		set, _, err = e.queueSet(ctx, tx, d.App, kinds, "final", at)
		return err
	}); err != nil {
		return false, err
	}
	switch {
	case skip:
		return true, nil
	case set != nil:
		e.audit(ctx, "backup.create", d.ID, "trigger=final set=%d kinds=%s", set.ID, strings.Join(kinds, ","))
		return false, nil
	}
	if enabled {
		late, expired := []*store.BackupRun{}, false
		for _, r := range runs {
			if active(r.Status) {
				late = append(late, r)
				expired = expired || at.Sub(r.CreatedAt.Time) > finalMost
			}
		}
		if len(late) > 0 && !expired {
			return false, nil
		}
		for _, r := range late {
			if err := e.finish(ctx, r, at, outcome{err: "the final backup did not finish in time", leave: true}); err != nil {
				return false, err
			}
		}
	}
	return true, e.keepUntil(ctx, d.ID, plus(at, e.options().KeepDeleted))
}

// start starts the jobs of queued runs, as many as fit.
func (e *Engine) start(ctx context.Context, now store.Time) error {
	queued, err := store.BackupRuns(ctx, e.DB, "status = 'queued' ORDER BY CASE WHEN `trigger` = 'final' THEN 0 ELSE 1 END, id") // a deletion waits for that one
	if err != nil || len(queued) == 0 {
		return err
	}
	jobs, err := running(ctx, e.DB)
	if err != nil {
		return err
	}
	servers := map[int64]bool{} // that a job talks to: one at a time
	for _, r := range jobs {
		if r.Kind != "db" || r.Trigger == "export" {
			continue
		}
		dbs, err := store.Databases(ctx, e.DB, "d.app_id = ?", r.AppID)
		if err != nil {
			return err
		}
		for _, d := range dbs {
			servers[d.Server.ID] = true
		}
	}
	all, err := store.AllBackupBytes(ctx, e.DB)
	if err != nil {
		return err
	}
	for _, r := range queued {
		if len(jobs) >= max(1, e.options().AtOnce) {
			break
		}
		s, err := e.source(ctx, e.DB, r.AppID)
		if err != nil {
			return err
		}
		b, err := store.BackupsOf(ctx, e.DB, r.AppID)
		if err != nil {
			return err
		}
		wait, why, err := e.ready(ctx, r, s, b, jobs, servers, all)
		if err != nil {
			return err
		}
		if wait {
			continue
		}
		if why == "" {
			var j *Job
			if j, why, err = e.job(ctx, r, s, b); err != nil {
				return err
			}
			if why == "" {
				if err := e.Runner.Start(ctx, j); err != nil {
					logged("starting a job", err, "run", r.ID)
					why = notStarted
				} else {
					r.Status, r.StartedAt, r.Job = "running", now, text(j.Name)
					if _, err := store.SaveBackupRun(ctx, e.DB, r, "queued"); err != nil {
						return err
					}
					if jobs = append(jobs, r); r.Kind == "db" && s.Database != nil {
						servers[s.Database.Server.ID] = true
					}
				}
			}
		}
		if why != "" {
			if err := e.finish(ctx, r, now, outcome{err: why}); err != nil {
				return err
			}
		}
	}
	return nil
}

// ready reports whether a queued run has to wait, or why it can't be done at all.
func (e *Engine) ready(ctx context.Context, r *store.BackupRun, s *source, b *store.Backups, jobs []*store.BackupRun, servers map[int64]bool, all int64) (wait bool, why string, err error) {
	restore, export := r.Trigger == "restore", r.Trigger == "export"
	same := func(o *store.BackupRun) bool { return o.AppID == r.AppID && o.Kind == r.Kind }
	if (r.Trigger == "delete" || r.Trigger == "prune" || r.Trigger == "purge") && slices.ContainsFunc(jobs, same) {
		return true, "", nil // it needs the repository for itself
	}
	if restore && r.Set.Valid { // of an app's own backup: not without the backup that is made before it
		before, err := store.BackupRuns(ctx, e.DB, "set_id = ? AND kind = ? AND "+isBackup, r.Set, r.Kind)
		if err != nil {
			return false, "", err
		}
		if slices.ContainsFunc(before, func(o *store.BackupRun) bool { return active(o.Status) }) {
			return true, "", nil
		}
		if !slices.ContainsFunc(before, func(o *store.BackupRun) bool { return o.Status == "succeeded" }) {
			return false, "the safety backup taken before the restore did not finish, so nothing was restored", nil
		}
	}
	if r.Kind == "package" && slices.ContainsFunc(jobs, func(o *store.BackupRun) bool { return o.Kind == "package" }) {
		return true, "", nil // the namespace has disk space for one
	}
	if s == nil || b == nil && !restore && !export {
		return false, "the app no longer exists", nil
	}
	kept := export && b != nil && !b.Purged.Valid && b.KeptUntil.Valid // only administrators can ask for that
	if s.DeletedAt.Valid && r.Trigger != "final" && r.Trigger != "purge" && r.Trigger != "prune" && !kept {
		return false, "the app was deleted", nil
	}
	if r.Kind == "db" && r.Trigger != "purge" && r.Trigger != "export" && r.Trigger != "delete" {
		if s.Database == nil {
			return false, "the app has no database", nil
		}
		if servers[s.Database.Server.ID] {
			return true, "", nil
		}
	}
	if !isBackupRun(r) {
		return false, "", nil
	}
	switch most := e.options().BucketMost; {
	case b.Locked && r.Trigger != "final":
		why = lockedText
	case b.Size() >= e.Most(ctx, b):
		why = e.fullText(ctx, b)
	case all >= e.Total(ctx):
		why = platformFull
	case r.Kind == "bucket" && s.Bucket != nil && s.Bucket.Size > most:
		why = fmt.Sprintf("the bucket is larger than the %d MB a backup can copy", most>>20)
	}
	return false, why, nil
}

// kindsOf are the different kinds among some runs, sorted.
func kindsOf(runs []*store.BackupRun) []string {
	out := map[string]bool{}
	for _, r := range runs {
		out[r.Kind] = true
	}
	return slices.Sorted(maps.Keys(out))
}
