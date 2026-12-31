package backup

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Refusal is why something can't be done, in words for the person who asked for it.
type Refusal struct {
	Status int
	Text   string
	Wait   int // seconds until it can be, 0 = that doesn't depend on time
}

func (r *Refusal) Error() string { return r.Text }

func refuse(status int, format string, args ...any) error {
	return &Refusal{Status: status, Text: fmt.Sprintf(format, args...)}
}

const (
	purgedText      = "The repository for that backup has been purged."
	expiredText     = "This backup's snapshot has been removed by retention; pick a newer one."
	unfinishedText  = "That backup run didn't finish successfully, so there is no snapshot to restore."
	unfitText       = "Only database and blob storage backups can be restored."
	noRunText       = "We can't find that backup run."
	noSetText       = "We can't find that backup."
	noDownloadsText = "Downloads aren't available right now. Ask an administrator."
)

func missing(b *store.Backups) bool { return b == nil || !b.Password.Valid || b.Purged.Valid }

// room refuses a restore into an app without the right place for it.
func room(s *source, kind, app, its string) error {
	switch {
	case kind == "db" && s.Database == nil:
		return refuse(422, "%s has no database to restore into.", app)
	case kind == "bucket" && s.Bucket == nil:
		return refuse(422, "%s has no blob storage to restore into.", app)
	case kind == "bucket" && s.Bucket.Over:
		return refuse(422, "%s bucket is over its quota (read-only). Free space first.", its)
	}
	return nil
}

// RestoreInto queues a restore of any app's backup into an app, for an administrator. The app that it is of only gets it
// while nothing writes there: suspended, and if over is set.
func (e *Engine) RestoreInto(ctx context.Context, from *store.BackupRun, target *store.App, over bool, now time.Time) (run *store.BackupRun, err error) {
	ctx = e.Settings.Hold(ctx)
	err = e.DB.HoldBackups(ctx, target.ID, func(tx *store.Tx, _ *store.Backups) error {
		s, err := e.source(ctx, tx, target.ID)
		if err != nil {
			return err
		}
		if stopped, err := projectStopped(ctx, tx, s.App); err != nil {
			return err
		} else if stopped {
			return refuse(403, "The target app's project is suspended, so nothing can be restored into it. Unsuspend the project first.")
		}
		b, err := store.BackupsOf(ctx, tx, from.AppID)
		if err != nil {
			return err
		}
		switch {
		case from.Trigger == "purge" || from.Trigger == "restore" || from.Kind != "db" && from.Kind != "bucket":
			return refuse(422, unfitText)
		case from.Status != "succeeded" || from.Snapshot.String == "":
			return refuse(422, unfinishedText)
		case from.Expired.Valid:
			return refuse(409, expiredText)
		case missing(b):
			return refuse(410, purgedText)
		case s.ID == from.AppID && !over:
			return refuse(409, "That would overwrite the app the backup came from. Restore into another app, or pass overwrite_source on a suspended app.")
		case s.ID == from.AppID && s.Status != "suspended":
			return refuse(409, "Suspend the app first: restoring over the source app is only allowed while it is suspended.")
		}
		if err := room(s, from.Kind, "The target app", "The target app's"); err != nil {
			return err
		}
		if r, err := busy(ctx, tx, s.ID); err != nil {
			return err
		} else if r != nil {
			return refuse(409, "A backup or restore is already queued or running for the target app.")
		}
		run = &store.BackupRun{AppID: s.ID, Kind: from.Kind, Trigger: "restore", CreatedAt: store.At(now), Source: number(from.ID)}
		return e.DB.AddBackupRun(ctx, tx, run)
	})
	return run, err
}

// Restore queues a restore of one of an app's own backups, for its owner, and a backup of what is there now to go first.
func (e *Engine) Restore(ctx context.Context, app, from int64, now time.Time) (run, safety *store.BackupRun, err error) {
	ctx, at := e.Settings.Hold(ctx), store.At(now)
	a, err := e.source(ctx, e.DB, app)
	if err != nil {
		return nil, nil, err
	}
	err = e.DB.WithBackups(ctx, app, e.OnByDefault(ctx, a.App), at, func(tx *store.Tx, b *store.Backups) error {
		s, err := e.source(ctx, tx, app)
		if err != nil {
			return err
		}
		if s.Status == "suspended" {
			return refuse(403, "This app is suspended, so nothing can be restored into it.")
		}
		if stopped, err := projectStopped(ctx, tx, s.App); err != nil {
			return err
		} else if stopped {
			return refuse(403, "The app's project is suspended, so nothing can be restored into it.")
		}
		src, err := store.OneBackupRun(ctx, tx, "id = ? AND app_id = ? AND status != 'deleted'", from, app)
		if err != nil {
			return err
		}
		switch {
		case src == nil:
			return refuse(404, noRunText)
		case !isBackupRun(src) || src.Kind != "db" && src.Kind != "bucket":
			return refuse(422, unfitText)
		case src.Status == "deleting":
			return refuse(409, "That backup is being deleted.")
		case src.Status != "succeeded" || src.Snapshot.String == "":
			return refuse(422, unfinishedText)
		case src.Expired.Valid:
			return refuse(409, expiredText)
		case missing(b):
			return refuse(410, purgedText)
		case b.Locked:
			return refuse(403, lockedText+" Existing backups are kept.")
		}
		if err := room(s, src.Kind, "This app", "The app's"); err != nil {
			return err
		}
		if r, err := busy(ctx, tx, app); err != nil {
			return err
		} else if r != nil {
			return refuse(409, "A backup or restore is already queued or running for this app.")
		}
		recent, err := Restores(ctx, tx, app, at)
		if err != nil {
			return err
		}
		if most := e.options().RestoresPerDay; len(recent) >= most {
			wait := waitFor(recent, most, day, at)
			return &Refusal{429, fmt.Sprintf("You can restore %d time%s per day for this app. Try again in %d minutes.", most, many(most), max(1, wait/60)), wait}
		}
		if b.Size() >= e.Most(ctx, b) {
			return refuse(409, "There is no room in this app's backup storage for the safety backup taken before a restore. Delete a backup you no longer need, then try again.")
		}
		if all, err := store.AllBackupBytes(ctx, tx); err != nil {
			return err
		} else if all >= e.total(ctx) {
			return refuse(409, platformFull)
		}
		set, runs, err := e.queueSet(ctx, tx, s.App, []string{src.Kind}, "manual", at)
		if err != nil {
			return err
		}
		safety = runs[0]
		run = &store.BackupRun{AppID: app, Kind: src.Kind, Trigger: "restore", CreatedAt: at, Source: number(src.ID), Set: number(set.ID)}
		if err := e.DB.AddBackupRun(ctx, tx, run); err != nil {
			return err
		}
		return e.DB.AddEvent(ctx, tx, app, at, "restore", fmt.Sprintf("A restore of the %s backup from %s UTC was requested.", src.Kind, src.CreatedAt.UTC().Format("2006-01-02 15:04")),
			fmt.Sprintf("restore-%d", run.ID))
	})
	return run, safety, err
}

func many(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// waitFor is how many seconds it takes until fewer than most of these times are within a period.
func waitFor(recent []time.Time, most int, period time.Duration, now store.Time) int {
	if most <= 0 { // never
		return int(period / time.Second)
	}
	return int(recent[len(recent)-most].Add(period).Sub(now.Time)/time.Second) + 1
}

// Restores are the times of the restores that an app had in the last day, oldest first. One that found its snapshot gone
// changed nothing and doesn't count.
func Restores(ctx context.Context, q store.Q, app int64, now store.Time) (out []time.Time, err error) {
	runs, err := store.BackupRuns(ctx, q, "app_id = ? AND `trigger` = 'restore' AND created_at > ? ORDER BY created_at", app, plus(now, -day))
	for _, r := range runs {
		if r.Status != "failed" || !strings.Contains(r.Error.String, snapshotGone) {
			out = append(out, r.CreatedAt.Time)
		}
	}
	return out, err
}

// inUse reports whether something works with the repository of one part of an app's data, or is about to. Other deletions
// don't count: they wait for each other.
func inUse(ctx context.Context, q store.Q, app int64, kind string) (bool, error) {
	n, err := store.Count(ctx, q, "SELECT COUNT(*) FROM backup_runs WHERE "+isActive+" AND (app_id = ? AND kind = ? AND `trigger` != 'delete' "+
		"OR `trigger` = 'restore' AND source_run_id IN (SELECT id FROM backup_runs WHERE app_id = ? AND kind = ?))", app, kind, app, kind)
	return n > 0, err
}

func inUseText(kind string) error {
	return refuse(409, "A backup, restore, download or delete is already queued or running for this app's %s backups. Try again when it finishes.", label(kind))
}

// dropExports removes the finished downloads among some exports, so that none outlives its backup.
func (e *Engine) dropExports(ctx context.Context, tx *store.Tx, exports []*store.BackupRun, now store.Time) (gone []*store.BackupRun, err error) {
	var keys []string
	for _, x := range exports {
		if active(x.Status) {
			return nil, refuse(409, "A download of that backup is being prepared. Try again when it finishes.")
		}
		if x.Key.Valid && e.ExportState(x, now.Time) == "ready" {
			gone, keys = append(gone, x), append(keys, x.Key.String)
		}
	}
	if len(gone) == 0 {
		return nil, nil
	}
	if err := e.Runner.DeleteExports(ctx, keys); err != nil {
		logged("deleting exports", err)
		return nil, refuse(503, "We couldn't remove the prepared download of this backup. Try again in a minute.")
	}
	for _, x := range gone {
		was := x.Status
		x.Status = "expired"
		if _, err := store.SaveBackupRun(ctx, tx, x, was); err != nil {
			return nil, err
		}
	}
	return gone, nil
}

// queueDelete queues the deletion of one finished backup.
func (e *Engine) queueDelete(ctx context.Context, tx *store.Tx, r *store.BackupRun, now store.Time) (*store.BackupRun, error) {
	was := r.Status
	r.Status = "deleting"
	if _, err := store.SaveBackupRun(ctx, tx, r, was); err != nil {
		return nil, err
	}
	d := &store.BackupRun{AppID: r.AppID, Kind: r.Kind, Trigger: "delete", CreatedAt: now, Source: number(r.ID), Set: r.Set}
	return d, e.DB.AddBackupRun(ctx, tx, d)
}

// held runs fn while nothing else can change an app's backups.
func (e *Engine) held(ctx context.Context, app int64, fn func(context.Context, *store.Tx, *store.Backups) error) error {
	ctx = e.Settings.Hold(ctx)
	return e.DB.HoldBackups(ctx, app, func(tx *store.Tx, b *store.Backups) error {
		if missing(b) {
			return refuse(410, purgedText)
		}
		return fn(ctx, tx, b)
	})
}

// Delete queues the deletion of the backup of one part of an app's data. gone are the downloads that went with it.
func (e *Engine) Delete(ctx context.Context, app, run int64, now store.Time) (queued *store.BackupRun, gone []*store.BackupRun, err error) {
	err = e.held(ctx, app, func(ctx context.Context, tx *store.Tx, _ *store.Backups) error {
		r, err := store.OneBackupRun(ctx, tx, "id = ? AND app_id = ?", run, app)
		if err != nil {
			return err
		}
		if r != nil && r.Status == "deleting" {
			return refuse(409, "That backup is already being deleted.")
		}
		if r == nil || !isBackupRun(r) || r.Status != "succeeded" || r.Snapshot.String == "" || labels[r.Kind] == "" {
			return refuse(422, "Only a finished database, blob storage or volume backup can be deleted.")
		}
		if used, err := inUse(ctx, tx, app, r.Kind); err != nil {
			return err
		} else if used {
			return inUseText(r.Kind)
		}
		exports, err := store.BackupRuns(ctx, tx, "app_id = ? AND `trigger` = 'export' AND (source_run_id = ? OR set_id = ? AND kind = 'package') ORDER BY id", app, r.ID, r.Set)
		if err != nil {
			return err
		}
		if gone, err = e.dropExports(ctx, tx, exports, now); err != nil {
			return err
		}
		queued, err = e.queueDelete(ctx, tx, r, now)
		return err
	})
	return queued, gone, err
}

// DeleteSet queues the deletion of a whole backup. Parts that failed have nothing to delete and are gone at once.
func (e *Engine) DeleteSet(ctx context.Context, app, set int64, now store.Time) (queued, gone []*store.BackupRun, err error) {
	err = e.held(ctx, app, func(ctx context.Context, tx *store.Tx, _ *store.Backups) error {
		s, err := store.OneBackupSet(ctx, tx, set)
		if err != nil {
			return err
		}
		if s == nil || s.AppID != app || s.Deletion.String == "deleted" {
			return refuse(404, noSetText)
		}
		of, err := parts(ctx, tx, s)
		if err != nil {
			return err
		}
		runs := of[s.ID]
		is := func(match func(string) bool) bool {
			return slices.ContainsFunc(runs, func(r *store.BackupRun) bool { return match(r.Status) })
		}
		if s.Deletion.String == "deleting" || is(func(st string) bool { return st == "deleting" }) {
			return refuse(409, "That backup is already being deleted.")
		}
		if is(active) {
			return refuse(409, "That backup is still being taken. Try again when it finishes.")
		}
		stored := func(r *store.BackupRun) bool { return r.Status == "succeeded" && r.Snapshot.String != "" }
		ids := []int64{}
		for _, r := range runs {
			ids = append(ids, r.ID)
			if stored(r) {
				if used, err := inUse(ctx, tx, app, r.Kind); err != nil {
					return err
				} else if used {
					return inUseText(r.Kind)
				}
			}
		}
		in, args := store.In(ids)
		exports, err := store.BackupRuns(ctx, tx, "app_id = ? AND `trigger` = 'export' AND (set_id = ? OR source_run_id IN "+in+") ORDER BY id", append([]any{app, set}, args...)...)
		if err != nil {
			return err
		}
		if gone, err = e.dropExports(ctx, tx, exports, now); err != nil {
			return err
		}
		for _, r := range runs {
			if stored(r) {
				d, err := e.queueDelete(ctx, tx, r, now)
				if err != nil {
					return err
				}
				queued = append(queued, d)
				continue
			}
			was := r.Status
			r.Status = "deleted"
			if _, err := store.SaveBackupRun(ctx, tx, r, was); err != nil {
				return err
			}
		}
		state := "deleting"
		if len(queued) == 0 {
			state = "deleted"
		}
		return store.SetDeletion(ctx, tx, set, text(state))
	})
	return queued, gone, err
}

// ExportState is how a download is doing: queued, running, ready, failed or expired.
func (e *Engine) ExportState(r *store.BackupRun, now time.Time) string {
	if r.Status != "succeeded" {
		return r.Status
	}
	if !now.Before(e.ExportUntil(r)) {
		return "expired"
	}
	return "ready"
}

// ExportUntil is when a finished download is removed.
func (e *Engine) ExportUntil(r *store.BackupRun) time.Time {
	at := r.Finished
	if !at.Valid {
		at = r.CreatedAt
	}
	return at.Add(e.options().ExportFor)
}

// limited refuses another download while there is one being made, or after too many within an hour.
func limited(exports []*store.BackupRun, most int, now store.Time) error {
	var recent []time.Time
	for _, x := range slices.Backward(exports) {
		if active(x.Status) {
			return refuse(409, "Another download is being prepared for this app. Wait for it to finish.")
		}
		if x.Status != "failed" && now.Sub(x.CreatedAt.Time) < time.Hour {
			recent = append(recent, x.CreatedAt.Time)
		}
	}
	if len(recent) < most {
		return nil
	}
	slices.SortFunc(recent, time.Time.Compare)
	wait := waitFor(recent, most, time.Hour, now)
	return &Refusal{429, fmt.Sprintf("You can prepare %d backup download%s per hour for this app (failed downloads don't count). Try again in %d minutes.", most, many(most), max(1, wait/60)), wait}
}

// export queues a download, unless there is one already that of recognizes.
func (e *Engine) export(ctx context.Context, tx *store.Tx, r *store.BackupRun, extension string, of func(*store.BackupRun) bool) (run *store.BackupRun, made bool, err error) {
	all, err := store.BackupRuns(ctx, tx, "app_id = ? AND `trigger` = 'export' ORDER BY id DESC", r.AppID)
	if err != nil {
		return nil, false, err
	}
	for _, x := range all {
		if of(x) && (active(x.Status) || x.Status == "succeeded" && x.Finished.Valid && e.ExportState(x, r.CreatedAt.Time) == "ready") {
			return x, false, nil
		}
	}
	if err := limited(all, e.Settings.Int(ctx, "backup_export_max_per_hour"), r.CreatedAt); err != nil {
		return nil, false, err
	}
	if err := e.DB.AddBackupRun(ctx, tx, r); err != nil {
		return nil, false, err
	}
	r.Key = text(fmt.Sprintf("%s%d/%d.%s", config.ExportPrefix, r.AppID, r.ID, extension))
	_, err = store.SaveBackupRun(ctx, tx, r, r.Status)
	return r, true, err
}

// Export queues a download of the backup of one part of an app's data. made is false when there is one already.
func (e *Engine) Export(ctx context.Context, app int64, src *store.BackupRun, now store.Time) (run *store.BackupRun, made bool, err error) {
	switch {
	case !e.options().ExportsSafe():
		return nil, false, refuse(503, noDownloadsText)
	case src.AppID != app || !isBackupRun(src) || labels[src.Kind] == "":
		return nil, false, refuse(422, "Only database, blob storage and volume backups can be downloaded.")
	case src.Status != "succeeded" || src.Snapshot.String == "":
		return nil, false, refuse(422, "That backup run didn't finish successfully, so there is nothing to download.")
	}
	err = e.held(ctx, app, func(ctx context.Context, tx *store.Tx, _ *store.Backups) error {
		extension := "tar.gz"
		if src.Kind == "db" {
			dbs, err := store.Databases(ctx, tx, "d.app_id = ?", app)
			if err != nil {
				return err
			}
			if extension = "sql.gz"; len(dbs) > 0 && dbs[0].Server.Engine == "pg" {
				extension = "pgdump"
			}
		}
		run, made, err = e.export(ctx, tx, &store.BackupRun{AppID: app, Kind: src.Kind, Trigger: "export", CreatedAt: now, Source: number(src.ID)}, extension,
			func(x *store.BackupRun) bool { return x.Source == number(src.ID) })
		return err
	})
	return run, made, err
}

// ExportSet queues a download of a whole backup, as one file.
func (e *Engine) ExportSet(ctx context.Context, app, set int64, now store.Time) (run *store.BackupRun, made bool, err error) {
	if !e.options().ExportsSafe() {
		return nil, false, refuse(503, noDownloadsText)
	}
	if s, err := store.OneBackupSet(ctx, e.DB, set); err != nil {
		return nil, false, err
	} else if s == nil || s.AppID != app || s.Deletion.Valid {
		return nil, false, refuse(404, noSetText)
	}
	err = e.held(ctx, app, func(ctx context.Context, tx *store.Tx, _ *store.Backups) error {
		s, err := store.OneBackupSet(ctx, tx, set)
		if err != nil {
			return err
		}
		if s == nil || s.Deletion.Valid {
			return refuse(409, "That backup is being deleted.")
		}
		of, err := parts(ctx, tx, s)
		if err != nil {
			return err
		}
		some := false
		for _, r := range of[set] {
			if active(r.Status) || r.Status == "deleting" {
				return refuse(409, "That backup is still being taken. Download it when it finishes.")
			}
			some = some || r.Status == "succeeded" && r.Snapshot.String != ""
		}
		if !some {
			return refuse(422, "No part of that backup finished successfully, so there is nothing to download.")
		}
		run, made, err = e.export(ctx, tx, &store.BackupRun{AppID: app, Kind: "package", Trigger: "export", CreatedAt: now, Set: number(set)}, "tar.gz",
			func(x *store.BackupRun) bool { return x.Set == number(set) })
		return err
	})
	return run, made, err
}

var unsafeInName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// FileName is what a download is saved as. Apps' names are free text, and only a few characters are safe in a header and in
// a path everywhere.
func FileName(app string, r *store.BackupRun) string {
	stem := strings.Trim(unsafeInName.ReplaceAllString(app, "_"), "._-")
	if stem = store.Cut(stem, 60); stem == "" {
		stem = "app"
	}
	if r.Kind == "package" {
		return fmt.Sprintf("%s-backup%d.tar.gz", stem, r.Set.Int64)
	}
	_, extension, _ := strings.Cut(r.Key.String[strings.LastIndexByte(r.Key.String, '/')+1:], ".")
	return fmt.Sprintf("%s-%s-backup%d.%s", stem, r.Kind, r.Source.Int64, extension)
}
