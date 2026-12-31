package backup

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/store"
)

// What the pages about backups show, and what their buttons do, besides the requests in requests.go.

const (
	accountFactor = 5 // times the hourly limit of an app is that of all apps of a project
	staleDaily    = 36 * time.Hour
	staleWeekly   = 8 * day
)

// Kinds are the parts of an app's data that can be backed up now.
func (e *Engine) Kinds(ctx context.Context, a *store.App) ([]string, error) {
	all, err := e.sources(ctx, e.DB, a)
	if err != nil {
		return nil, err
	}
	return e.kinds(all[0]), nil
}

// VolumeNote is why an app's volume isn't backed up, "" when it is or there is none.
func (e *Engine) VolumeNote(a *store.App) string {
	if e.HasVolume(a) && !e.Config.Work.VolumeBackups {
		return NeedsKey
	}
	return ""
}

// HasData reports whether an app has something to back up, or will have.
func HasData(a *store.App) bool { return a.WantDB || a.WantStorage || a.VolumeGi.Int64 != 0 }

// nothing explains why some parts of an app's data can't be backed up now.
func (e *Engine) nothing(a *store.App, asked, has []string) error {
	lacks := func(kind string) bool { return slices.Contains(asked, kind) && !slices.Contains(has, kind) }
	note, why := e.VolumeNote(a), "This app has no database, blob storage or volume to back up."
	switch {
	case lacks("volume"):
		why = "This app has no volume to back up."
	case lacks("bucket"):
		if note, why = "", "This app has no blob storage to back up."; a.WantStorage {
			why = "This app has no blob storage to back up yet."
		}
	case len(asked) > 0 && !lacks("db"):
		return nil
	case a.WantDB:
		why = "This app has no database to back up yet."
	}
	if note != "" {
		why = note
	}
	return refuse(422, "%s", why)
}

// soon is a refusal until enough of an hour's backups are longer ago, or nil.
func soon(recent []time.Time, most int, now store.Time, text string) error {
	if len(recent) < most {
		return nil
	}
	wait := waitFor(recent, most, time.Hour, now)
	return &Refusal{429, fmt.Sprintf("%s Try again in %d minutes.", text, max(1, wait/60)), wait}
}

// BackUp queues a backup that someone asks for: of these parts of the app's data, or of all.
func (e *Engine) BackUp(ctx context.Context, a *store.App, kinds []string, now store.Time) (set *store.BackupSet, runs []*store.BackupRun, err error) {
	ctx = e.Settings.Hold(ctx)
	has, err := e.Kinds(ctx, a)
	if err != nil {
		return nil, nil, err
	}
	if len(kinds) == 0 {
		kinds = has
	}
	if err := e.nothing(a, kinds, has); err != nil {
		return nil, nil, err
	}
	full := ""
	err = e.DB.WithBackups(ctx, a.ID, e.OnByDefault(ctx, a), now, func(tx *store.Tx, b *store.Backups) error {
		if b.Locked {
			return refuse(403, LockedText)
		}
		if r, err := busy(ctx, tx, a.ID); err != nil {
			return err
		} else if r != nil {
			return refuse(409, "A backup is already queued or running for this app.")
		}
		hourly := e.Settings.Int(ctx, "backup_manual_per_hour")
		mine, err := store.ManualBackups(ctx, tx, a, false, now.Ago(time.Hour))
		if err != nil {
			return err
		}
		if err := soon(mine, hourly, now, fmt.Sprintf("You can start %d backup%s per hour for this app.", hourly, many(hourly))); err != nil {
			return err
		}
		all, err := store.ManualBackups(ctx, tx, a, true, now.Ago(time.Hour))
		if err != nil {
			return err
		}
		if err := soon(all, hourly*accountFactor, now, "You've started a lot of backups across your apps this hour."); err != nil {
			return err
		}
		if b.Size() >= e.Most(ctx, b) {
			full = e.fullText(ctx, b)
			return nil
		}
		if used, err := store.AllBackupBytes(ctx, tx); err != nil {
			return err
		} else if used >= e.Total(ctx) {
			return refuse(409, "Backup storage for the platform is full right now. Try again later or ask an administrator.")
		}
		set, runs, err = e.queueSet(ctx, tx, a, kinds, "manual", now)
		return err
	})
	if err != nil || full == "" {
		return set, runs, err
	}
	going, err := e.rollOff(ctx, a.ID, 1, "storage_full", now)
	logged("making room for a backup", err, "app", a.ID)
	if going > 0 {
		return nil, nil, refuse(409, "%s The oldest backup is being removed to make room; try again in a few minutes.", full)
	}
	return nil, nil, refuse(409, "%s Delete a backup you no longer need, then try again.", full)
}

// Configure changes what an app's owner or an administrator sets for its backups.
func (e *Engine) Configure(ctx context.Context, a *store.App, now store.Time, change func(*store.Backups) error) error {
	ctx = e.Settings.Hold(ctx)
	return e.DB.WithBackups(ctx, a.ID, e.OnByDefault(ctx, a), now, func(tx *store.Tx, b *store.Backups) error {
		if err := change(b); err != nil {
			return err
		}
		return store.ConfigureBackups(ctx, tx, b)
	})
}

// State is how an app's backups are doing: disabled, pending (there is none yet), ok, stale or failing.
func State(b *store.Backups, now time.Time) string {
	if b == nil || !b.Enabled || b.Locked || b.Schedule == "off" {
		return "disabled"
	}
	most, since, fine := staleDaily, b.CreatedAt, "pending"
	if b.Schedule == "weekly" {
		most = staleWeekly
	}
	if b.Succeeded.Valid {
		since, fine = b.Succeeded, "ok"
	}
	switch {
	case slices.Contains([]string{b.Status.String, b.Database.Status.String, b.Bucket.Status.String, b.Volume.Status.String}, "failed"):
		return "failing"
	case now.Sub(since.Time) > most:
		return "stale"
	}
	return fine
}

// Whole is a backup with its parts.
type Whole struct {
	*store.BackupSet
	Parts []*store.BackupRun
}

// Backups are an app's backups, the newest first.
func (e *Engine) Backups(ctx context.Context, app int64, most int) (out []*Whole, err error) {
	sets, err := store.BackupSets(ctx, e.DB, "app_id = ? AND (delete_status IS NULL OR delete_status != 'deleted') ORDER BY created_at DESC, id DESC LIMIT ?", app, most)
	if err != nil {
		return nil, err
	}
	of, err := parts(ctx, e.DB, sets...)
	for _, s := range sets {
		if len(of[s.ID]) > 0 {
			out = append(out, &Whole{s, of[s.ID]})
		}
	}
	return out, err
}

// PartsOf names the parts of one backup, separated by commas.
func (e *Engine) PartsOf(ctx context.Context, s *store.BackupSet) (string, error) {
	of, err := parts(ctx, e.DB, s)
	kinds := make([]string, len(of[s.ID]))
	for i, r := range of[s.ID] {
		kinds[i] = r.Kind
	}
	return strings.Join(kinds, ","), err
}

// Exports are an app's downloads that are worth showing, the newest first: not those that are gone, and failed ones for an hour.
func (e *Engine) Exports(ctx context.Context, app int64, now time.Time) (out []*store.BackupRun, err error) {
	all, err := store.BackupRuns(ctx, e.DB, "app_id = ? AND `trigger` = 'export' ORDER BY created_at DESC, id DESC", app)
	for _, x := range all {
		at := x.Finished
		if !at.Valid {
			at = x.CreatedAt
		}
		if state := e.ExportState(x, now); state != "expired" && (state != "failed" || now.Sub(at.Time) < time.Hour) {
			out = append(out, x)
		}
	}
	return out, err
}
