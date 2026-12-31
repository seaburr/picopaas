package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/backup"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Backups of apps and of the platform's own database. Port of app/routers/backups.py and parts of app/routers/admin.py. No
// request talks to the cluster: it queues a run, and the reconciler starts the job.

const (
	backupsOff    = "Backups aren't enabled on this platform."
	backupsNotSet = "Backups are enabled but the backup storage isn't configured yet. Ask an administrator."
	noBackup      = "We can't find that backup run."
	noSet         = "We can't find that backup."
	noDownload    = "We can't find that download."
	noSuchApp     = "We can't find that app."

	backupsShown = 30
	linkLife     = 10 * time.Minute // a download link; whoever has it can use it until then
)

// canBackUp refuses what needs backups while the platform has none.
func (s *Server) canBackUp() error {
	switch {
	case !s.cfg.BackupsOn:
		return fail(422, backupsOff)
	case !s.cfg.Work.Backups:
		return fail(503, backupsNotSet)
	}
	return nil
}

func moment(t time.Time) any { return store.At(t).JSON() }

// --- what the API shows ---

func backupOut(b *store.BackupRun) pyjson.Obj {
	return pyjson.Obj{{K: "id", V: b.ID}, {K: "kind", V: b.Kind}, {K: "trigger", V: b.Trigger}, {K: "status", V: b.Status}, {K: "created_at", V: b.CreatedAt.JSON()},
		{K: "started_at", V: b.StartedAt.JSON()}, {K: "finished_at", V: b.Finished.JSON()}, {K: "bytes_added", V: number(b.Added)}, {K: "repo_bytes", V: number(b.Repo)},
		{K: "snapshot_id", V: nullable(b.Snapshot)}, {K: "snapshot_expired_at", V: b.Expired.JSON()}, {K: "error", V: nullable(b.Error)},
		{K: "source_run_id", V: number(b.Source)}, {K: "set_id", V: number(b.Set)}, {K: "export", V: nil}, {K: "failed_export", V: nil}}
}

func set(o pyjson.Obj, key string, v any) {
	o[slices.IndexFunc(o, func(kv pyjson.KV) bool { return kv.K == key })].V = v
}

// downloads are the newest ones of each run or backup: a live one, and one that failed within the hour.
type downloads struct{ live, failed map[int64]*store.BackupRun }

func (d *downloads) add(id int64, x *store.BackupRun, state string) {
	to := d.live
	if state == "failed" {
		to = d.failed
	}
	if to[id] == nil {
		to[id] = x
	}
}

// show adds what there is of these to a run or a backup.
func (s *Server) show(o pyjson.Obj, d *downloads, id int64, now time.Time) {
	if x := d.live[id]; x != nil {
		state, until := s.backups.ExportState(x, now), any(nil)
		if state == "ready" {
			until = moment(s.backups.ExportUntil(x))
		}
		set(o, "export", pyjson.Obj{{K: "id", V: x.ID}, {K: "status", V: state}, {K: "available_until", V: until}})
	} else if x := d.failed[id]; x != nil {
		why, at := x.Error.String, x.Finished
		if why == "" {
			why = "the download could not be prepared"
		}
		if !at.Valid {
			at = x.CreatedAt
		}
		set(o, "failed_export", pyjson.Obj{{K: "id", V: x.ID}, {K: "error", V: why}, {K: "at", V: at.JSON()}})
	}
}

// exportsOf sorts an app's downloads by what they are of.
func (s *Server) exportsOf(ctx context.Context, app int64, now time.Time) (runs, sets downloads, err error) {
	all, err := s.backups.Exports(ctx, app, now)
	runs = downloads{map[int64]*store.BackupRun{}, map[int64]*store.BackupRun{}}
	sets = downloads{map[int64]*store.BackupRun{}, map[int64]*store.BackupRun{}}
	for _, x := range all {
		if state := s.backups.ExportState(x, now); x.Kind == "package" && x.Set.Valid {
			sets.add(x.Set.Int64, x, state)
		} else if x.Source.Valid {
			runs.add(x.Source.Int64, x, state)
		}
	}
	return runs, sets, err
}

func (s *Server) setOut(w *backup.Whole, d *downloads, now time.Time) pyjson.Obj {
	parts, size, finished, going := make([]pyjson.Obj, len(w.Parts)), int64(0), store.Time{}, false
	for i, p := range w.Parts {
		parts[i] = pyjson.Obj{{K: "run_id", V: p.ID}, {K: "kind", V: p.Kind}, {K: "status", V: p.Status}, {K: "bytes_added", V: number(p.Added)}, {K: "error", V: nullable(p.Error)},
			{K: "snapshot_expired_at", V: p.Expired.JSON()}}
		if p.Status == "succeeded" {
			size += p.Added.Int64
		}
		if going = going || p.Status == "queued" || p.Status == "running"; p.Finished.Valid && p.Finished.After(finished.Time) {
			finished = p.Finished
		}
	}
	if going {
		finished = store.Time{}
	}
	out := pyjson.Obj{{K: "id", V: w.ID}, {K: "trigger", V: w.Trigger}, {K: "created_at", V: w.CreatedAt.JSON()}, {K: "finished_at", V: finished.JSON()},
		{K: "status", V: backup.Status(w.BackupSet, w.Parts)}, {K: "size_bytes", V: size}, {K: "parts", V: parts}, {K: "export", V: nil}, {K: "failed_export", V: nil}}
	s.show(out, d, w.ID, now)
	return out
}

func (s *Server) backupsOut(ctx context.Context, a *store.App) (*response, error) {
	e, now := s.backups, time.Now()
	ctx = s.set.Hold(ctx)
	b, err := store.BackupsOf(ctx, s.db, a.ID)
	if err != nil {
		return nil, err
	}
	kinds, err := e.Kinds(ctx, a)
	if err != nil {
		return nil, err
	}
	held, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM backup_sets WHERE app_id = ? AND delete_status IS NULL", a.ID)
	if err != nil {
		return nil, err
	}
	sets, runs := []pyjson.Obj{}, []pyjson.Obj{}
	if s.cfg.BackupsOn {
		ofRuns, ofSets, err := s.exportsOf(ctx, a.ID, now)
		if err != nil {
			return nil, err
		}
		whole, err := e.Backups(ctx, a.ID, backupsShown)
		if err != nil {
			return nil, err
		}
		for _, w := range whole {
			sets = append(sets, s.setOut(w, &ofSets, now))
		}
		all, err := store.BackupRuns(ctx, s.db, "app_id = ? AND `trigger` NOT IN ('purge', 'export', 'delete', 'prune') AND status != 'deleted' ORDER BY created_at DESC, id DESC LIMIT ?",
			a.ID, backupsShown)
		if err != nil {
			return nil, err
		}
		for _, x := range all {
			o := backupOut(x)
			s.show(o, &ofRuns, x.ID, now)
			runs = append(runs, o)
		}
	}
	on, state, schedule := s.cfg.BackupsOn && e.OnByDefault(ctx, a), "disabled", "daily"
	if on {
		state = "pending"
	}
	if b != nil {
		on, state, schedule = b.Enabled && !b.Locked, backup.State(b, now), b.Schedule
	} else {
		b = &store.Backups{}
	}
	var why, says, note any
	if b.Locked {
		text := backup.LockedText
		if why = nullable(b.Why); b.Why.String != "" {
			text += " Reason: " + b.Why.String
		}
		says = text
	}
	if n := e.VolumeNote(a); n != "" {
		note = n
	}
	each := make([]pyjson.Obj, len(kinds))
	for i, k := range kinds {
		p := map[string]*store.PartBackup{"db": &b.Database, "bucket": &b.Bucket, "volume": &b.Volume}[k]
		each[i] = pyjson.Obj{{K: "kind", V: k}, {K: "last_backup_at", V: p.At.JSON()}, {K: "last_status", V: nullable(p.Status)}, {K: "last_error", V: nullable(p.Error)},
			{K: "last_bytes", V: number(p.Added)}, {K: "repo_bytes", V: p.Bytes}}
	}
	most := e.Most(ctx, b)
	return &response{status: 200, value: pyjson.Obj{{K: "feature_enabled", V: s.cfg.BackupsOn}, {K: "configured", V: s.cfg.Work.BackupStore}, {K: "enabled", V: on},
		{K: "admin_disabled", V: b.Locked}, {K: "admin_disabled_reason", V: why}, {K: "admin_disabled_message", V: says},
		{K: "max_held", V: s.set.Int(ctx, "backup_max_held_per_app")}, {K: "held", V: held}, {K: "manual_per_hour", V: s.set.Int(ctx, "backup_manual_per_hour")},
		{K: "export_per_hour", V: s.set.Int(ctx, "backup_export_max_per_hour")}, {K: "storage_full", V: b.Size() >= most}, {K: "cap_override", V: b.Most.Int64 != 0},
		{K: "schedule", V: schedule}, {K: "state", V: state}, {K: "kinds", V: each}, {K: "last_backup_at", V: b.At.JSON()}, {K: "last_success_at", V: b.Succeeded.JSON()},
		{K: "last_status", V: nullable(b.Status)}, {K: "last_error", V: nullable(b.Error)}, {K: "next_backup_at", V: b.Next.JSON()}, {K: "repo_bytes", V: b.Size()},
		{K: "cap_bytes", V: most}, {K: "backups", V: sets},
		{K: "volume_backups", V: pyjson.Obj{{K: "has_volume", V: e.HasVolume(a)}, {K: "available", V: slices.Contains(kinds, "volume")}, {K: "note", V: note}}},
		{K: "runs", V: runs}}}, nil
}

func (s *Server) appBackups(r *request, a *store.App) (*response, error) {
	return s.backupsOut(r.Context(), a)
}

// --- making them ---

func (s *Server) backUp(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	var kinds []string
	var e2 error
	if r.sent && r.body != nil {
		m, err := pyval.Body(r.body, true)
		if e2 = err; err == nil {
			kinds, _ = m.OneOfList("kinds", "db", "volume", "bucket")
			e2 = m.Done()
		}
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.managed(r, id)
	if err != nil {
		return nil, err
	}
	if err := s.canBackUp(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	made, runs, err := s.backups.BackUp(ctx, a, kinds, store.Now())
	if err != nil {
		return nil, err
	}
	out, of := make([]pyjson.Obj, len(runs)), make([]string, len(runs))
	for i, x := range runs {
		out[i], of[i] = backupOut(x), x.Kind
	}
	s.db.Audit(ctx, r.user, "", "backup.create", "app", a.ID, fmt.Sprintf("trigger=manual set=%d kinds=%s", made.ID, strings.Join(of, ",")))
	return &response{status: 202, value: out}, nil
}

func (s *Server) configureBackups(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var on, sent bool
	var schedule string
	if e2 == nil {
		on, sent = m.Bool("enabled", false, true)
		schedule, _ = m.OneOf("schedule", false, true, "daily", "weekly", "off")
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.managed(r, id)
	if err != nil {
		return nil, err
	}
	if err := s.canBackUp(); err != nil {
		return nil, err
	}
	ctx, now := r.Context(), store.Now()
	kinds, err := s.backups.Kinds(ctx, a)
	if err != nil {
		return nil, err
	}
	if len(kinds) == 0 && !backup.HasData(a) {
		return nil, fail(422, "This app has no database, blob storage or volume to back up.")
	}
	says := ""
	if err := s.backups.Configure(ctx, a, now, func(b *store.Backups) error {
		if b.Locked && (on || schedule == "daily" || schedule == "weekly") {
			return fail(403, backup.LockedText)
		}
		was := fmt.Sprintf("(was enabled=%s schedule=%s)", pyStr(b.Enabled), b.Schedule)
		if sent {
			b.Enabled = on
		}
		if schedule != "" {
			b.Schedule = schedule
		}
		if b.Schedule == "off" {
			b.Next = store.Time{}
		} else if b.Enabled && (schedule != "" || on) && !b.Next.Valid {
			b.Next = s.backups.Next(a.ID, now.Time, b.Schedule)
		}
		says = fmt.Sprintf("enabled=%s schedule=%s %s", pyStr(b.Enabled), b.Schedule, was)
		return nil
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "backup.config_changed", "app", a.ID, says)
	return s.backupsOut(ctx, a)
}

// --- one of them ---

// backupPath reads the two ids of a path below an app's backups, and finds the app. With frozen, its project may be suspended.
func (s *Server) backupPath(r *request, param string, frozen bool, bodies ...error) (*store.App, int64, error) {
	id, e1 := r.id("app_id")
	what, e2 := r.id(param)
	if err := pyval.Join(append([]error{e1, e2}, bodies...)...); err != nil {
		return nil, 0, err
	}
	if frozen && !r.user.Admin() {
		a, err := s.memberAppIf(r, id, notThere, true)
		return a, what, err
	}
	a, err := s.managed(r, id)
	return a, what, err
}

// runOf finds a run of an app's backups.
func (s *Server) runOf(ctx context.Context, app, id int64) (*store.BackupRun, error) {
	b, err := store.OneBackupRun(ctx, s.db, "id = ? AND app_id = ?", id, app)
	if err == nil && b == nil {
		return nil, fail(404, noBackup)
	}
	return b, err
}

func (s *Server) setOf(ctx context.Context, app, id int64) (*store.BackupSet, error) {
	b, err := store.OneBackupSet(ctx, s.db, id)
	if err == nil && (b == nil || b.AppID != app || b.Deletion.String == "deleted") {
		return nil, fail(404, noSet)
	}
	return b, err
}

func (s *Server) restoreBackup(r *request) (*response, error) {
	m, bad := pyval.Body(r.body, r.sent)
	var confirm string
	if bad == nil {
		confirm, _ = m.Str("confirm", pyval.Str{Required: true, Max: 253})
		bad = m.Done()
	}
	a, id, err := s.backupPath(r, "run_id", false, bad)
	if err != nil {
		return nil, err
	}
	if err := s.canBackUp(); err != nil {
		return nil, err
	}
	if a.Status == "suspended" {
		return nil, fail(403, "This app is suspended, so nothing can be restored into it.")
	}
	ctx := r.Context()
	src, err := s.runOf(ctx, a.ID, id)
	if err != nil {
		return nil, err
	}
	if src.Status == "deleted" {
		return nil, fail(404, noBackup)
	}
	if confirm != a.Name {
		return nil, fail(422, "Type the app's name exactly to confirm the restore.")
	}
	run, safety, err := s.backups.Restore(ctx, a.ID, id, time.Now())
	if err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "backup.restore_requested", "app", a.ID, fmt.Sprintf("run=%d from_run=%d kind=%s safety_run=%d", run.ID, src.ID, src.Kind, safety.ID))
	return &response{status: 202, value: append(backupOut(run), pyjson.KV{K: "safety_run_id", V: safety.ID})}, nil
}

func (s *Server) restoreInto(r *request) (*response, error) {
	id, e1 := r.id("run_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var to int64
	var over bool
	if e2 == nil {
		to, _ = m.ID("target_app_id", true, false)
		over, _ = m.Bool("overwrite_source", false, false)
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	if err := s.canBackUp(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	src, err := store.OneBackupRun(ctx, s.db, "id = ?", id)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, fail(404, noBackup)
	}
	target, err := store.FindApp(ctx, s.db, "id = ?", to)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, fail(404, "We can't find the target app. It may have been deleted.")
	}
	run, err := s.backups.RestoreInto(ctx, src, target, over, time.Now())
	if err != nil {
		return nil, err
	}
	says := fmt.Sprintf("run=%d from_run=%d from_app=%d kind=%s", run.ID, src.ID, src.AppID, src.Kind)
	if target.ID == src.AppID {
		says += " overwrite_source"
	}
	s.db.Audit(ctx, r.user, "", "backup.restore", "app", target.ID, says)
	return &response{status: 202, value: backupOut(run)}, nil
}

func (s *Server) deleteBackup(r *request) (*response, error) {
	a, id, err := s.backupPath(r, "run_id", false)
	if err != nil {
		return nil, err
	}
	if err := s.canBackUp(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	src, err := s.runOf(ctx, a.ID, id)
	if err != nil {
		return nil, err
	}
	if src.Status == "deleted" {
		return nil, fail(404, noBackup)
	}
	run, gone, err := s.backups.Delete(ctx, a.ID, id, store.Now())
	if err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "backup.delete", "app", a.ID, fmt.Sprintf("run=%d kind=%s snapshot=%s", src.ID, src.Kind, store.Cut(src.Snapshot.String, 8)))
	for _, x := range gone {
		s.db.Audit(ctx, r.user, "", "backup.export_deleted", "app", a.ID, fmt.Sprintf("export=%d run=%d reason=backup_deleted", x.ID, src.ID))
	}
	return &response{status: 202, value: pyjson.Obj{{K: "run_id", V: src.ID}, {K: "status", V: "deleting"}, {K: "delete_run_id", V: run.ID}}}, nil
}

func (s *Server) deleteSet(r *request) (*response, error) {
	a, id, err := s.backupPath(r, "set_id", false)
	if err != nil {
		return nil, err
	}
	if err := s.canBackUp(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if _, err := s.setOf(ctx, a.ID, id); err != nil {
		return nil, err
	}
	runs, gone, err := s.backups.DeleteSet(ctx, a.ID, id, store.Now())
	if err != nil {
		return nil, err
	}
	state, of, kinds, ids := "deleted", "-", "-", make([]any, len(runs))
	if len(runs) > 0 {
		from, what := make([]string, len(runs)), make([]string, len(runs))
		for i, x := range runs {
			ids[i], from[i], what[i] = x.ID, fmt.Sprint(x.Source.Int64), x.Kind
		}
		state, of, kinds = "deleting", strings.Join(from, ","), strings.Join(what, ",")
	}
	s.db.Audit(ctx, r.user, "", "backup.delete", "app", a.ID, fmt.Sprintf("set=%d runs=%s kinds=%s", id, of, kinds))
	for _, x := range gone {
		s.db.Audit(ctx, r.user, "", "backup.export_deleted", "app", a.ID, fmt.Sprintf("export=%d set=%d reason=backup_deleted", x.ID, id))
	}
	return &response{status: 202, value: pyjson.Obj{{K: "set_id", V: id}, {K: "status", V: state}, {K: "delete_run_ids", V: ids}}}, nil
}

// --- downloads ---

// exportOut describes a download, with a link to a finished one if link is true.
func (s *Server) exportOut(ctx context.Context, a *store.App, x *store.BackupRun, link bool) (out pyjson.Obj, linked bool, err error) {
	state, file := s.backups.ExportState(x, time.Now()), ""
	if x.Key.String != "" {
		known := x.Set.Valid && x.Kind == "package"
		if !known && x.Source.Valid {
			n, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM backup_runs WHERE id = ?", x.Source.Int64)
			if err != nil {
				return nil, false, err
			}
			known = n > 0
		}
		if known {
			file = backup.FileName(a.Name, x)
		}
	}
	out = pyjson.Obj{{K: "export_id", V: x.ID}, {K: "run_id", V: x.Source.Int64}, {K: "set_id", V: number(x.Set)}, {K: "kind", V: x.Kind}, {K: "status", V: state},
		{K: "filename", V: nil}, {K: "size_bytes", V: nil}, {K: "url", V: nil}, {K: "url_expires_in", V: nil}, {K: "available_until", V: nil}, {K: "error", V: nil},
		{K: "created_at", V: x.CreatedAt.JSON()}}
	if state == "failed" {
		set(out, "error", nullable(x.Error))
	}
	if file == "" {
		return out, false, nil
	}
	if set(out, "filename", file); state != "ready" {
		return out, false, nil
	}
	set(out, "size_bytes", number(x.Added))
	set(out, "available_until", moment(s.backups.ExportUntil(x)))
	if !link {
		return out, false, nil
	}
	url, err := s.backups.Runner.Link(ctx, x.Key.String, file, linkLife)
	if err != nil {
		return nil, false, fail(503, "We couldn't prepare the download link. Try again in a minute.")
	}
	set(out, "url", url)
	set(out, "url_expires_in", int64(linkLife/time.Second))
	return out, true, nil
}

func (s *Server) exported(ctx context.Context, a *store.App, x *store.BackupRun) (*response, error) {
	out, _, err := s.exportOut(ctx, a, x, false)
	return &response{status: 202, value: out}, err
}

func (s *Server) exportBackup(r *request) (*response, error) {
	a, id, err := s.backupPath(r, "run_id", true)
	if err != nil {
		return nil, err
	}
	if err := s.canBackUp(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	src, err := s.runOf(ctx, a.ID, id)
	if err != nil {
		return nil, err
	}
	x, made, err := s.backups.Export(ctx, a.ID, src, store.Now())
	if err != nil {
		return nil, err
	}
	if made {
		s.db.Audit(ctx, r.user, "", "backup.download", "app", a.ID, fmt.Sprintf("run=%d kind=%s export=%d", src.ID, src.Kind, x.ID))
	}
	return s.exported(ctx, a, x)
}

// packSet queues a download of a whole backup. more is added to the line in the audit log.
func (s *Server) packSet(r *request, a *store.App, id int64, more string) (*response, error) {
	if err := s.canBackUp(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	b, err := s.setOf(ctx, a.ID, id)
	if err != nil {
		return nil, err
	}
	x, made, err := s.backups.ExportSet(ctx, a.ID, id, store.Now())
	if err != nil {
		return nil, err
	}
	if made {
		kinds, err := s.backups.PartsOf(ctx, b)
		if err != nil {
			return nil, err
		}
		s.db.Audit(ctx, r.user, "", "backup.download", "app", a.ID, fmt.Sprintf("set=%d kinds=%s export=%d%s", id, kinds, x.ID, more))
	}
	return s.exported(ctx, a, x)
}

func (s *Server) exportSet(r *request) (*response, error) {
	a, id, err := s.backupPath(r, "set_id", true)
	if err != nil {
		return nil, err
	}
	return s.packSet(r, a, id, "")
}

func (s *Server) listExports(r *request, a *store.App) (*response, error) {
	ctx := r.Context()
	all, err := s.backups.Exports(ctx, a.ID, time.Now())
	out := make([]pyjson.Obj, len(all))
	for i, x := range all {
		if out[i], _, err = s.exportOut(ctx, a, x, false); err != nil {
			break
		}
	}
	return &response{status: 200, value: out}, err
}

// showExport answers with a download, and with a new link if it is ready. The log says so, but never has the link in it.
func (s *Server) showExport(r *request, a *store.App, id int64, more string) (*response, error) {
	ctx := r.Context()
	x, err := store.OneBackupRun(ctx, s.db, "id = ? AND app_id = ? AND `trigger` = 'export'", id, a.ID)
	if err != nil {
		return nil, err
	}
	if x == nil {
		return nil, fail(404, noDownload)
	}
	out, linked, err := s.exportOut(ctx, a, x, true)
	if err != nil {
		return nil, err
	}
	if linked {
		from, of := "None", ""
		if x.Source.Valid {
			from = fmt.Sprint(x.Source.Int64)
		}
		if x.Set.Valid {
			of = fmt.Sprintf(" set=%d", x.Set.Int64)
		}
		s.db.Audit(ctx, r.user, "", "backup.download_link", "app", a.ID, fmt.Sprintf("export=%d run=%s%s kind=%s expires_in=%d%s", x.ID, from, of, x.Kind, linkLife/time.Second, more))
	}
	return &response{status: 200, value: out}, nil
}

func (s *Server) getExport(r *request) (*response, error) {
	a, id, err := s.backupPath(r, "export_id", false)
	if err != nil {
		return nil, err
	}
	return s.showExport(r, a, id, "")
}

// --- administrators ---

// appWithBackups finds an app for the administrators' pages about its backups; deleted ones only if any is true.
func (s *Server) appWithBackups(ctx context.Context, id int64, any bool) (*store.App, error) {
	all, err := store.AnyApps(ctx, s.db, "id = ? AND (? OR deleted_at IS NULL)", id, any)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, fail(404, noSuchApp)
	}
	return all[0], nil
}

func (s *Server) adminBackups(r *request) (*response, error) {
	id, err := r.id("app_id")
	if err != nil {
		return nil, err
	}
	a, err := s.appWithBackups(r.Context(), id, false)
	if err != nil {
		return nil, err
	}
	return s.backupsOut(r.Context(), a)
}

// limitBackups turns an app's backups off for its owner, or on again, and sets how much they may take.
func (s *Server) limitBackups(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var lock, sent, sized bool
	var reason string
	var most sql.NullInt64
	if e2 == nil {
		lock, sent = m.Bool("admin_disabled", false, true)
		reason, _ = m.Str("reason", pyval.Str{Nullable: true, Max: 255})
		sized = m.Has("max_bytes")
		most.Int64, most.Valid = m.Int("max_bytes", false, true, 1<<20, 0)
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	a, err := s.appWithBackups(ctx, id, false)
	if err != nil {
		return nil, err
	}
	if err := s.canBackUp(); err != nil {
		return nil, err
	}
	if reason = pyval.Strip(reason); lock && reason == "" {
		return nil, fail(422, "Give a reason; the app's owner will see it.")
	}
	if held := s.set.Hold(ctx); most.Int64 > min(int64(s.set.Int(held, "backup_override_max_bytes_per_app")), s.backups.Total(held)) {
		return nil, fail(422, "A per-app ceiling can't exceed the per-app backup ceiling or the platform total.")
	}
	type line struct{ action, detail string }
	var log []line
	if err := s.backups.Configure(ctx, a, store.Now(), func(b *store.Backups) error {
		switch {
		case sent && lock != b.Locked:
			b.Locked, b.Why = lock, sql.NullString{}
			if log = append(log, line{"backup.admin_enabled", "lock lifted"}); lock {
				b.Why, log[0] = sql.NullString{String: reason, Valid: true}, line{"backup.admin_disabled", "reason=" + reason}
			}
		case lock && reason != b.Why.String:
			b.Why = sql.NullString{String: reason, Valid: true}
			log = append(log, line{"backup.admin_disabled", "reason=" + reason + " (updated)"})
		}
		if sized && most != b.Most {
			if b.Most = most; most.Valid {
				log = append(log, line{"backup.ceiling_set", fmt.Sprintf("max_bytes=%d", most.Int64)})
			} else {
				log = append(log, line{"backup.ceiling_set", "max_bytes=default"})
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, l := range log {
		s.db.Audit(ctx, r.user, "", l.action, "app", a.ID, l.detail)
	}
	return s.backupsOut(ctx, a)
}

func (s *Server) adminSets(r *request) (*response, error) {
	id, err := r.id("app_id")
	if err != nil {
		return nil, err
	}
	ctx, now := r.Context(), time.Now()
	a, err := s.appWithBackups(ctx, id, true)
	if err != nil {
		return nil, err
	}
	b, err := store.BackupsOf(ctx, s.db, a.ID)
	if err != nil {
		return nil, err
	}
	owners, err := s.ownersOf(ctx, a)
	if err != nil {
		return nil, err
	}
	sets := []pyjson.Obj{}
	if s.cfg.BackupsOn {
		_, of, err := s.exportsOf(ctx, a.ID, now)
		if err != nil {
			return nil, err
		}
		clear(of.failed) // the page doesn't show those
		whole, err := s.backups.Backups(ctx, a.ID, backupsShown)
		if err != nil {
			return nil, err
		}
		for _, w := range whole {
			sets = append(sets, s.setOut(w, &of, now))
		}
	}
	if b == nil {
		b = &store.Backups{}
	}
	var until any
	if a.DeletedAt.Valid {
		until = b.KeptUntil.JSON()
	}
	return &response{status: 200, value: pyjson.Obj{{K: "app_id", V: a.ID}, {K: "app_name", V: a.Name}, {K: "owner_email", V: owners[a.ID]}, {K: "deleted", V: a.DeletedAt.Valid},
		{K: "purge_after", V: until}, {K: "purged", V: b.Purged.Valid}, {K: "backups", V: sets}}}, nil
}

// anyAppPath is backupPath for an administrator, who can also download what is left of a deleted app.
func (s *Server) anyAppPath(r *request, param string) (*store.App, int64, error) {
	id, e1 := r.id("app_id")
	what, e2 := r.id(param)
	if err := pyval.Join(e1, e2); err != nil {
		return nil, 0, err
	}
	a, err := s.appWithBackups(r.Context(), id, true)
	return a, what, err
}

func (s *Server) adminExportSet(r *request) (*response, error) {
	a, id, err := s.anyAppPath(r, "set_id")
	if err != nil {
		return nil, err
	}
	more := " admin"
	if a.DeletedAt.Valid {
		more += " deleted_app"
	}
	return s.packSet(r, a, id, more)
}

func (s *Server) adminGetExport(r *request) (*response, error) {
	a, id, err := s.anyAppPath(r, "export_id")
	if err != nil {
		return nil, err
	}
	return s.showExport(r, a, id, " admin")
}

// --- the platform's own database ---

func (s *Server) backUpPlatform(r *request) (*response, error) {
	if !s.backups.PlatformOn() {
		return nil, fail(409, "Platform database backups aren't active (backups off, bucket not configured, or the platform DB isn't MySQL).")
	}
	ctx := r.Context()
	run, err := s.backups.BackUpPlatform(ctx, "manual", store.Now())
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, fail(409, "A platform database backup is already running.")
	}
	s.db.Audit(ctx, r.user, "", "platform_backup.create", "platform", "db", fmt.Sprintf("run=%d trigger=manual", run.ID))
	return &response{status: 202, value: pyjson.Obj{{K: "run_id", V: run.ID}, {K: "status", V: run.Status}}}, nil
}

// platformExportOut describes a download of the platform's database, with a link to a finished one if link is true. for is how
// many seconds that works, 0 when there is none.
func (s *Server) platformExportOut(ctx context.Context, x *store.PlatformBackup, link bool) (out pyjson.Obj, from, seconds int64, err error) {
	now, taken := time.Now(), x.CreatedAt
	if x.Snapshot.String != "" {
		src, err := store.OnePlatformBackup(ctx, s.db, "snapshot_id = ? AND status = 'succeeded' AND `trigger` NOT IN ('export', 'prune') ORDER BY id DESC", x.Snapshot)
		if err != nil {
			return nil, 0, 0, err
		}
		if src != nil {
			if from, taken = src.ID, src.Finished; !taken.Valid {
				taken = src.CreatedAt
			}
		}
	}
	state := backup.PlatformExportState(x, now)
	out = pyjson.Obj{{K: "export_id", V: x.ID}, {K: "run_id", V: from}, {K: "status", V: state}, {K: "created_at", V: x.CreatedAt.JSON()}, {K: "filename", V: nil},
		{K: "available_until", V: nil}, {K: "url", V: nil}, {K: "size_bytes", V: nil}, {K: "error", V: nil}}
	if state == "failed" {
		set(out, "error", nullable(x.Error))
	}
	if state != "ready" {
		return out, from, 0, nil
	}
	file, until := "picopaas-platform-db-"+taken.Format("2006-01-02")+".sql.gz", backup.PlatformExportUntil(x)
	set(out, "filename", file)
	set(out, "available_until", moment(until))
	set(out, "size_bytes", number(x.Added))
	left := min(linkLife, until.Sub(now)).Truncate(time.Second) // no link outlives the download
	if !link || left <= 0 {
		return out, from, 0, nil
	}
	url, err := s.backups.Runner.Link(ctx, backup.PlatformExportKey(x), file, left)
	if err != nil {
		return nil, 0, 0, fail(503, "The download link couldn't be created. Try again in a moment.")
	}
	set(out, "url", url)
	return out, from, int64(left / time.Second), nil
}

// exportPlatform queues a download of everything the platform knows, password hashes included. So it asks for the
// administrator's password again, with the same limits as a login.
func (s *Server) exportPlatform(r *request) (*response, error) {
	id, e1 := r.id("run_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var password string
	if e2 == nil {
		password, _ = m.Str("password", pyval.Str{Required: true, Min: 1, Max: 1024})
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx, ip := r.Context(), clientIP(r.Request)
	if err := s.limit.CheckLogin(ctx, ip, r.user.Email); err != nil {
		return nil, err
	}
	refused := func(why any) {
		s.db.Audit(ctx, r.user, "", "platform_backup.download_refused", "platform", "db", fmt.Sprintf("run=%d reason=%v", id, why))
	}
	if !security.VerifyPassword(password, r.user.PasswordHash) {
		s.limit.LoginFailed(ctx, ip, r.user.Email)
		refused("wrong_password")
		return nil, fail(403, "That password is wrong. Enter your own current password to download the platform backup.")
	}
	s.limit.ClearLogin(ctx, r.user.Email)
	src, err := store.OnePlatformBackup(ctx, s.db, "id = ? AND `trigger` != 'export'", id)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, fail(404, "We can't find that platform backup.")
	}
	x, made, err := s.backups.ExportPlatform(ctx, src, r.user.ID, store.Now())
	if no, is := errors.AsType[*backup.Refusal](err); is {
		refused(no.Status)
	}
	if err != nil {
		return nil, err
	}
	if made {
		s.db.Audit(ctx, r.user, "", "platform_backup.download", "platform", "db", fmt.Sprintf("run=%d export=%d", src.ID, x.ID))
	}
	out, _, _, err := s.platformExportOut(ctx, x, false)
	return &response{status: 202, value: out}, err
}

func (s *Server) getPlatformExport(r *request) (*response, error) {
	id, err := r.id("export_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	x, err := store.OnePlatformBackup(ctx, s.db, "id = ? AND `trigger` = 'export'", id)
	if err != nil {
		return nil, err
	}
	if x == nil {
		return nil, fail(404, noDownload)
	}
	if !x.By.Valid || x.By.Int64 != r.user.ID { // only who asked for it may have it
		s.db.Audit(ctx, r.user, "", "platform_backup.download_refused", "platform", "db", fmt.Sprintf("export=%d reason=other_admin", x.ID))
		return nil, fail(404, noDownload)
	}
	out, from, seconds, err := s.platformExportOut(ctx, x, true)
	if err != nil {
		return nil, err
	}
	if seconds > 0 {
		s.db.Audit(ctx, r.user, "", "platform_backup.download_link", "platform", "db", fmt.Sprintf("export=%d run=%d expires_in=%d", x.ID, from, seconds))
	}
	return &response{status: 200, value: out}, nil
}
