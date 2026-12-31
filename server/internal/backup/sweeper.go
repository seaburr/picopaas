package backup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	sweptKey    = "backup_sweeper_last"
	sweptMost   = 255 // characters of a setting
	sweptErrors = 3
	sweptRepos  = 10
	emptyFor    = time.Hour // before a backup without any parts is removed
)

// cleanedKeys are what a sweep counts, in the order in which they are shown.
var cleanedKeys = []string{"runs_failed", "runs_finished", "queued_failed", "deletes_reverted", "jobs", "pods", "secrets", "exports", "uploads_aborted", "sets_removed", "export_rows"}

// Sweeping is what one sweep did.
type Sweeping struct {
	At      store.Time
	Cleaned map[string]int
	Errors  []string
	Orphans []int64 // apps that have repositories, but that the platform doesn't know. They are only reported.
}

func (s *Sweeping) failed(what string, err error) {
	if err != nil {
		logged("sweeping "+what, err)
		s.Errors = append(s.Errors, what+": failed")
	}
}

func (s *Sweeping) cleaned() pyjson.Obj {
	out := pyjson.Obj{}
	for _, k := range cleanedKeys {
		if n := s.Cleaned[k]; n > 0 {
			out = append(out, pyjson.KV{K: k, V: n})
		}
	}
	return out
}

func (s *Sweeping) json(errors []string, orphans []int64, cleaned pyjson.Obj) string {
	ids := make([]any, len(orphans))
	for i, id := range orphans {
		ids[i] = id
	}
	out, _ := pyjson.Marshal(pyjson.Obj{{K: "last_run_at", V: s.At.JSON()}, {K: "cleaned", V: cleaned}, {K: "errors", V: errors}, {K: "orphan_repos", V: ids}},
		pyjson.Options{Compact: true, ASCII: true})
	return string(out)
}

// Sweep cleans up what a crash, a restart or a lost job left behind, so that nothing keeps running forever or costs space that
// nobody sees. It goes on after an error, and stores what it did for the health page.
func (e *Engine) Sweep(ctx context.Context, now time.Time) (*Sweeping, error) {
	if !e.Config.Work.Backups {
		return nil, nil
	}
	ctx = e.Settings.Hold(ctx)
	s := &Sweeping{At: store.At(now), Cleaned: map[string]int{}, Errors: []string{}, Orphans: []int64{}}
	s.failed("runs", errors.Join(e.sweepRuns(ctx, s), e.sweepDeletions(ctx, s)))
	s.failed("kubernetes objects", e.sweepCluster(ctx, s))
	e.sweepBucket(ctx, s)
	s.failed("rows", e.sweepRows(ctx, s))
	s.Errors = s.Errors[:min(len(s.Errors), sweptErrors)]
	if did := s.cleaned(); len(did) > 0 {
		words := make([]string, len(did))
		for i, kv := range did {
			words[i] = fmt.Sprintf("%s=%v", kv.K, kv.V)
		}
		e.DB.Audit(ctx, nil, "system", "backup.orphan_cleaned", "platform", nil, strings.Join(words, " "))
	}
	doc := ""
	for _, try := range []func() string{ // what matters least goes first when it doesn't fit
		func() string { return s.json(s.Errors, s.Orphans, s.cleaned()) },
		func() string { return s.json(s.Errors, s.Orphans[:min(len(s.Orphans), sweptRepos/2)], s.cleaned()) },
		func() string { return s.json([]string{}, []int64{}, s.cleaned()) },
		func() string { return s.json(s.Errors, []int64{}, pyjson.Obj{}) },
	} {
		if doc = try(); len(doc) <= sweptMost {
			break
		}
	}
	return s, e.DB.SaveSetting(ctx, sweptKey, doc, s.At, false)
}

// LastSweep is what the last sweep stored, in the API's form.
func (e *Engine) LastSweep(ctx context.Context) (pyjson.Obj, error) {
	out := pyjson.Obj{{K: "last_run_at", V: nil}, {K: "cleaned", V: pyjson.Obj{}}, {K: "errors", V: []any{}}, {K: "orphan_repos", V: []any{}}}
	raw, err := store.Setting(ctx, e.DB, sweptKey)
	if err != nil || raw == "" {
		return out, err
	}
	doc, err := pyjson.Unmarshal([]byte(raw))
	known, _ := doc.(pyjson.Obj)
	if err != nil {
		return out, nil // unreadable is like never
	}
	for i := range out {
		if v, ok := known.Get(out[i].K); ok {
			out[i].V = v
		}
	}
	return out, nil
}

// sweepRuns ends the runs that nobody ended. One whose time isn't up yet is left alone.
func (e *Engine) sweepRuns(ctx context.Context, s *Sweeping) error {
	o := e.options()
	late, err := store.BackupRuns(ctx, e.DB, "status = 'running' AND COALESCE(started_at, created_at) < ? ORDER BY id", plus(s.At, -o.Deadline))
	if err != nil {
		return err
	}
	for _, r := range late[:min(len(late), o.SweepMost)] {
		state := Ended{State: "missing"}
		if r.Job.Valid {
			if state, err = e.Runner.Status(ctx, namespace(r), r.Job.String); err != nil {
				s.failed(fmt.Sprintf("run %d", r.ID), err)
				continue
			}
		}
		since := r.StartedAt
		if !since.Valid {
			since = r.CreatedAt
		}
		out, over := outcomeOf(state, s.At.Sub(since.Time) > o.Deadline+slack)
		if !over {
			continue
		}
		if err := e.finish(ctx, r, s.At, out); err != nil {
			return err
		}
		if out.ok {
			s.Cleaned["runs_finished"]++
		} else {
			s.Cleaned["runs_failed"]++
		}
	}
	never, err := store.BackupRuns(ctx, e.DB, "status = 'queued' AND created_at < ? ORDER BY id LIMIT ?", plus(s.At, -o.QueuedMost), o.SweepMost)
	if err != nil {
		return err
	}
	for _, r := range never {
		if err := e.finish(ctx, r, s.At, outcome{err: "never started (platform restart or queue lost)"}); err != nil {
			return err
		}
		s.Cleaned["queued_failed"]++
	}
	return nil
}

// sweepDeletions gives up on deletions that nothing works on anymore.
func (e *Engine) sweepDeletions(ctx context.Context, s *Sweeping) error {
	const by = "FROM backup_runs d WHERE d.source_run_id = backup_runs.id AND d.`trigger` = 'delete'"
	stuck, err := store.BackupRuns(ctx, e.DB, "status = 'deleting' AND NOT EXISTS (SELECT 1 "+by+" AND (d.status IN ('queued', 'running') OR COALESCE(d.finished_at, d.created_at) > ?)) "+
		"ORDER BY id LIMIT ?", plus(s.At, -e.options().Deadline), e.options().SweepMost)
	if err != nil {
		return err
	}
	for _, r := range stuck {
		if err := e.DB.HoldBackups(ctx, r.AppID, func(tx *store.Tx, _ *store.Backups) error {
			r.Status = "succeeded"
			if ok, err := store.SaveBackupRun(ctx, tx, r, "deleting"); err != nil || !ok {
				return err
			}
			key := fmt.Sprintf("backup-%d", r.ID)
			if err := store.ForgetEvent(ctx, tx, r.AppID, key); err != nil { // this may not be the first time
				return err
			}
			say := fmt.Sprintf("Deleting your %s backup was interrupted: %s. The backup is still there.", label(r.Kind), interrupted)
			s.Cleaned["deletes_reverted"]++
			return cmp.Or(e.DB.AddEvent(ctx, tx, r.AppID, s.At, "backup_failed", say, key), settle(ctx, tx, r.Set))
		}); err != nil {
			return err
		}
	}
	sets, err := store.BackupSets(ctx, e.DB, "delete_status = 'deleting' ORDER BY id LIMIT ?", e.options().SweepMost)
	if err != nil {
		return err
	}
	for _, set := range sets {
		if err := e.DB.HoldBackups(ctx, set.AppID, func(tx *store.Tx, _ *store.Backups) error { return settle(ctx, tx, number(set.ID)) }); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) sweepCluster(ctx context.Context, s *Sweeping) error {
	names, err1 := e.activeJobs(ctx)
	tenants, err2 := e.tenants(ctx, s.At)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	out, err := e.Runner.SweepOrphans(ctx, append([]string{Namespace}, tenants...), names, e.options().OrphanAge, e.options().SweepMost)
	maps.Copy(s.Cleaned, map[string]int{"jobs": out.Jobs, "pods": out.Pods, "secrets": out.Secrets})
	return err
}

func (e *Engine) sweepBucket(ctx context.Context, s *Sweeping) {
	keys, err := e.Runner.SweepExports(ctx, e.options().ExportFor)
	s.failed("export objects", cmp.Or(err, e.exportsGone(ctx, keys)))
	if err == nil {
		s.Cleaned["exports"] = len(keys)
	}
	n, err := e.Runner.AbortUploads(ctx, e.options().UploadAge, e.options().SweepMost)
	s.Cleaned["uploads_aborted"] = n
	s.failed("incomplete uploads", err)

	ids, err := e.Runner.Repositories(ctx)
	if err == nil {
		ids, err = store.WithoutBackups(ctx, e.DB, ids)
	}
	s.failed("repository listing", err)
	slices.Sort(ids)
	s.Orphans = append(s.Orphans, ids[:min(len(ids), sweptRepos)]...)
}

// sweepRows removes rows that nothing refers to, and downloads of backups that are gone.
func (e *Engine) sweepRows(ctx context.Context, s *Sweeping) error {
	most := e.options().SweepMost
	empty, err := store.BackupSets(ctx, e.DB, "created_at < ? AND id NOT IN (SELECT set_id FROM backup_runs WHERE set_id IS NOT NULL) ORDER BY id LIMIT ?", plus(s.At, -emptyFor), most)
	if err != nil {
		return err
	}
	for _, set := range empty {
		if err := store.ForgetBackupSet(ctx, e.DB, set.ID); err != nil {
			return err
		}
		s.Cleaned["sets_removed"]++
	}
	left, err := store.BackupRuns(ctx, e.DB, "`trigger` = 'export' AND kind != 'package' AND status = 'succeeded' AND source_run_id IS NOT NULL "+
		"AND source_run_id NOT IN (SELECT id FROM backup_runs) ORDER BY id LIMIT ?", most)
	if err != nil || len(left) == 0 {
		return err
	}
	var keys []string
	for _, r := range left {
		if r.Key.Valid {
			keys = append(keys, r.Key.String)
		}
	}
	if len(keys) > 0 {
		if err := e.Runner.DeleteExports(ctx, keys); err != nil {
			return err
		}
	}
	for _, r := range left {
		r.Status = "expired"
		if _, err := store.SaveBackupRun(ctx, e.DB, r, "succeeded"); err != nil {
			return err
		}
		s.Cleaned["export_rows"]++
	}
	return nil
}
