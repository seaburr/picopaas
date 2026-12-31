package backup

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// outcome is how a run ended.
type outcome struct {
	ok     bool
	result pyjson.Obj
	err    string
	leave  bool // its job, if any: someone else still looks after that
}

var (
	urls    = regexp.MustCompile(`[\pL\pN_]+://\S+`)
	secrets = regexp.MustCompile(`(?i)(password|secret|token|key)\s*[=:]\s*\S+`)
	path    = regexp.MustCompile(`^/(?:[\pL\pN_.@+-]+/)+[\pL\pN_.@+-]*`)
	crash   = regexp.MustCompile(`(?s)Traceback \(most recent call last\).*`)
)

const shownText = 200

// Redact makes an error text short, and takes addresses, keys and paths out of it.
func Redact(text, bucket string) string {
	t := secrets.ReplaceAllString(urls.ReplaceAllString(text, "<url>"), "$1=<redacted>")
	if len(bucket) >= 4 {
		t = strings.ReplaceAll(t, bucket, "<bucket>")
	}
	var b strings.Builder
	for before := rune(0); t != ""; {
		if m := path.FindString(t); m != "" && before != ':' && before != '_' && !unicode.IsLetter(before) && !unicode.IsDigit(before) {
			b.WriteString("<path>")
			before, _ = utf8.DecodeLastRuneInString(m)
			t = t[len(m):]
			continue
		}
		c, n := utf8.DecodeRuneInString(t)
		b.WriteString(t[:n])
		before, t = c, t[n:]
	}
	return store.Cut(strings.Join(strings.Fields(crash.ReplaceAllString(b.String(), "an internal error")), " "), shownText)
}

// amount reads a number of bytes that a job reported.
func amount(o pyjson.Obj, key string) sql.NullInt64 {
	switch v, _ := o.Get(key); v := v.(type) {
	case int64:
		return number(max(0, v))
	case float64:
		if !math.IsNaN(v) && math.Abs(v) < 1<<62 {
			return number(max(0, int64(v)))
		}
	}
	return sql.NullInt64{}
}

func word(o pyjson.Obj, key string) sql.NullString {
	v, _ := o.Get(key)
	s, _ := v.(string)
	return text(store.Cut(s, 64))
}

func (e *Engine) shown(failure string) string {
	return cmp.Or(Redact(failure, e.options().Bucket), "the backup failed")
}

// finish stores how a run ended, with everything that follows from it, and removes its job.
func (e *Engine) finish(ctx context.Context, r *store.BackupRun, now store.Time, o outcome) error {
	was, job := r.Status, r.Job.String
	src := &store.BackupRun{}
	gone := false
	if err := e.DB.HoldBackups(ctx, r.AppID, func(tx *store.Tx, b *store.Backups) error {
		r.Finished, r.Status, r.Error = now, "succeeded", sql.NullString{}
		if !o.ok {
			r.Status, r.Error = "failed", text(e.shown(o.err))
			if r.Trigger == "export" && strings.Contains(strings.ToLower(r.Error.String), "repository is not configured") {
				r.Error.String = "The backup tooling on the platform is older than this download needs. An administrator has to update it; try again later."
			}
		} else {
			switch {
			case r.Trigger == "export":
				r.Added = amount(o.result, "bytes")
			case r.Trigger == "prune":
				r.Repo = amount(o.result, "repo_bytes")
			case isBackupRun(r):
				r.Snapshot, r.Added, r.Repo = word(o.result, "snapshot_id"), amount(o.result, "bytes_added"), amount(o.result, "repo_bytes")
			}
		}
		if ok, err := store.SaveBackupRun(ctx, tx, r, was); err != nil || !ok {
			gone = !ok
			return err
		}
		return e.consequences(ctx, tx, r, src, b, now, o)
	}); err != nil || gone { // gone: someone else has finished it
		return err
	}
	if job != "" && !o.leave {
		logged("removing a job", e.Runner.Cleanup(ctx, namespace(r), job), "run", r.ID)
	}
	e.record(ctx, r, src, o.ok)
	return nil
}

// consequences are what the end of a run changes besides the run. They fill in src, the run that it is about.
func (e *Engine) consequences(ctx context.Context, tx *store.Tx, r, src *store.BackupRun, b *store.Backups, now store.Time, o outcome) error {
	if o.ok {
		if err := expire(ctx, tx, r, o.result, now); err != nil {
			return err
		}
	}
	if r.Source.Valid {
		found, err := store.OneBackupRun(ctx, tx, "id = ?", r.Source)
		if err != nil {
			return err
		}
		if found != nil {
			*src = *found
		}
	}
	if !o.ok && r.Trigger == "restore" && src.ID != 0 && !src.Expired.Valid && strings.Contains(r.Error.String, snapshotGone) {
		src.Expired = now
		if _, err := store.SaveBackupRun(ctx, tx, src, src.Status); err != nil {
			return err
		}
	}
	made := o.ok && isBackupRun(r)
	if used := amount(o.result, "used_bytes"); made && r.Kind == "volume" && used.Valid {
		if err := store.VolumeUse(ctx, tx, r.AppID, used.Int64, now); err != nil {
			return err
		}
	}
	if b != nil {
		p := part(b, r.Kind)
		switch {
		case r.Trigger == "prune" && r.Repo.Valid:
			p.Bytes = r.Repo.Int64
		case r.Trigger == "purge" && o.ok:
			b.Purged, p.Bytes = now, 0
		case r.Trigger == "purge": // try again tomorrow rather than right away
			b.KeptUntil = plus(now, day)
		case isBackupRun(r):
			p.At, p.Status, p.Error = now, text(r.Status), r.Error
			b.At, b.Status, b.Error = now, p.Status, p.Error
			if o.ok {
				p.Added, b.Succeeded = r.Added, now
				if r.Repo.Valid {
					p.Bytes = r.Repo.Int64
				}
			}
		}
	}
	if r.Trigger == "delete" && src.ID != 0 {
		if err := deleted(ctx, tx, r, src, b, o); err != nil {
			return err
		}
	}
	if b != nil {
		if err := store.SaveBackups(ctx, tx, b); err != nil {
			return err
		}
	}
	if !o.ok && (r.Trigger == "delete" || isBackupRun(r)) {
		say := fmt.Sprintf("Backup of your %s failed: %s. See the Backups card on the app page for details.", label(r.Kind), r.Error.String)
		if r.Trigger == "delete" {
			say = fmt.Sprintf("Deleting your %s backup failed: %s. The backup is still there.", label(r.Kind), r.Error.String)
		}
		if err := e.DB.AddEvent(ctx, tx, r.AppID, now, "backup_failed", say, fmt.Sprintf("backup-%d", r.ID)); err != nil {
			return err
		}
	}
	// A volume's backup runs beside its app, which is no place for the part that needs memory. The others do it themselves, but
	// that fails while something has locked the repository, and only this job removes old locks.
	if made && r.Kind == "volume" || !o.ok && isBackupRun(r) && r.Kind != "volume" && strings.Contains(o.err, retentionFailed) {
		return e.DB.AddBackupRun(ctx, tx, &store.BackupRun{AppID: r.AppID, Kind: r.Kind, Trigger: "prune", CreatedAt: now})
	}
	return nil
}

// expire marks the backups whose snapshots the retention rules removed. They know the start of a snapshot's id.
func expire(ctx context.Context, tx *store.Tx, r *store.BackupRun, result pyjson.Obj, now store.Time) error {
	v, _ := result.Get("forgotten")
	ids, _ := v.([]string)
	if len(ids) == 0 {
		return nil
	}
	runs, err := store.BackupRuns(ctx, tx, "app_id = ? AND kind = ? AND snapshot_id IS NOT NULL AND snapshot_expired_at IS NULL ORDER BY id", r.AppID, r.Kind)
	if err != nil {
		return err
	}
	for _, o := range runs {
		short := strings.ToLower(o.Snapshot.String)
		if len(short) >= 8 && slices.ContainsFunc(ids, func(id string) bool { return strings.HasPrefix(id, short) }) {
			o.Expired = now
			if _, err := store.SaveBackupRun(ctx, tx, o, o.Status); err != nil {
				return err
			}
		}
	}
	return nil
}

// deleted ends the deletion of src. The row stays, because downloads and restores refer to it.
func deleted(ctx context.Context, tx *store.Tx, r, src *store.BackupRun, b *store.Backups, o outcome) error {
	was := src.Status
	if o.ok {
		src.Status = "deleted"
	} else if was == "deleting" {
		src.Status = "succeeded"
	}
	if _, err := store.SaveBackupRun(ctx, tx, src, was); err != nil {
		return err
	}
	if err := settle(ctx, tx, r.Set); err != nil || !o.ok || b == nil {
		return err
	}
	p := part(b, src.Kind)
	if n := amount(o.result, "repo_bytes"); n.Valid {
		p.Bytes = n.Int64
	}
	if !src.Finished.Valid || !p.At.Valid || !p.At.Equal(src.Finished.Time) {
		return nil
	}
	// It was the last one, so the one before it is now.
	const ended = "app_id = ? AND " + isBackup + " AND finished_at IS NOT NULL AND status IN ('succeeded', 'failed')"
	const newest = " ORDER BY finished_at DESC, id DESC"
	runs, err := store.BackupRuns(ctx, tx, ended+newest, src.AppID)
	if err != nil {
		return err
	}
	*p = store.PartBackup{Bytes: p.Bytes}
	b.At, b.Status, b.Error, b.Succeeded = store.Time{}, sql.NullString{}, sql.NullString{}, store.Time{}
	for i, r := range runs {
		if i == 0 {
			b.At, b.Status, b.Error = r.Finished, text(r.Status), r.Error
		}
		if r.Status == "succeeded" && !b.Succeeded.Valid {
			b.Succeeded = r.Finished
		}
	}
	runs = slices.DeleteFunc(runs, func(r *store.BackupRun) bool { return r.Kind != src.Kind })
	if len(runs) > 0 {
		p.At, p.Status, p.Error = runs[0].Finished, text(runs[0].Status), runs[0].Error
	}
	if i := slices.IndexFunc(runs, func(r *store.BackupRun) bool { return r.Status == "succeeded" }); i >= 0 {
		p.Added = runs[i].Added
	}
	return nil
}

// settle ends the deletion of a whole backup once the deletions of its parts have: it's gone, or some of it is still there.
func settle(ctx context.Context, tx *store.Tx, set sql.NullInt64) error {
	if !set.Valid {
		return nil
	}
	s, err := store.OneBackupSet(ctx, tx, set.Int64)
	if err != nil || s == nil || s.Deletion.String != "deleting" {
		return err
	}
	if n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM backup_runs WHERE set_id = ? AND `trigger` = 'delete' AND "+isActive, s.ID); err != nil || n > 0 {
		return err
	}
	of, err := parts(ctx, tx, s)
	if err != nil {
		return err
	}
	state := text("deleted")
	if len(of[s.ID]) > 0 {
		state = sql.NullString{}
	}
	return store.SetDeletion(ctx, tx, s.ID, state)
}

// record puts the end of a run in the audit log.
func (e *Engine) record(ctx context.Context, r, src *store.BackupRun, ok bool) {
	k, failure := &e.options().Keep, ""
	keep := fmt.Sprintf("run=%d kind=%s keep=last:%d,daily:%d,weekly:%d,monthly:%d", r.ID, r.Kind, k.Last, k.Daily, k.Weekly, k.Monthly)
	if !ok {
		failure = ": " + r.Error.String
	}
	either := func(good, bad string) string {
		if ok {
			return good
		}
		return bad
	}
	did := fmt.Sprintf("%s %s%s%s", r.Kind, r.Trigger, tag(r), failure)
	switch r.Trigger {
	case "prune":
		e.audit(ctx, either("backup.pruned", "backup.prune_failed"), r.AppID, "%s%s", keep, failure)
	case "purge":
		e.audit(ctx, "backup.purged", r.AppID, "run=%d kind=%s result=%s%s", r.ID, r.Kind, r.Status, failure)
	case "delete":
		e.audit(ctx, either("backup.deleted", "backup.delete_failed"), r.AppID, "run=%s kind=%s snapshot=%s delete_run=%d%s%s", id(r.Source), r.Kind,
			store.Cut(src.Snapshot.String, 8), r.ID, tag(r), failure)
	case "export", "restore":
		e.audit(ctx, "backup."+r.Trigger+either("_succeeded", "_failed"), r.AppID, "run=%d from_run=%s %s", r.ID, id(r.Source), did)
	default:
		e.audit(ctx, either("backup.succeeded", "backup.failed"), r.AppID, "run=%d %s", r.ID, did)
		if ok && r.Kind != "volume" {
			e.audit(ctx, "backup.pruned", r.AppID, "%s", keep)
		}
	}
}
