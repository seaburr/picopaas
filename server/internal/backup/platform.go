package backup

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
)

// The platform's own database goes into a repository of its own, with a password of its own.
const (
	platformRepository = "platform/db"
	platformPassword   = "platform_backup_repo_password"
	platformKept       = 60  // runs
	platformScratch    = 256 // MiB, for a compressed dump
	platformBackup     = "`trigger` NOT IN ('export', 'prune')"
)

// PlatformOn reports whether the platform's own database is backed up. The jobs can only copy MySQL.
func (e *Engine) PlatformOn() bool {
	return e.Config.Work.Backups && e.options().Platform && strings.HasPrefix(e.Config.DatabaseURL, "mysql")
}

func (e *Engine) platformRepository(ctx context.Context, more ...vars) (vars, error) {
	token, err := store.Setting(ctx, e.DB, platformPassword)
	if err == nil && token == "" {
		if token, err = e.Box.Encrypt(newPassword()); err == nil {
			err = e.DB.SaveSetting(ctx, platformPassword, token, store.Now(), true)
		}
		if err == nil {
			token, err = store.Setting(ctx, e.DB, platformPassword)
		}
	}
	if err != nil {
		return nil, err
	}
	password, err := e.Box.Decrypt(token)
	if err != nil {
		return nil, impossible("the stored platform backup password can't be read (platform key changed)")
	}
	env := e.repository(platformRepository, password)
	for _, m := range more {
		maps.Copy(env, m)
	}
	return env, nil
}

func (e *Engine) platformDatabase() (vars, error) {
	const incomplete = impossible("DATABASE_URL is incomplete")
	u, err := url.Parse(e.Config.DatabaseURL)
	if err != nil {
		return nil, incomplete // the error itself would have the password
	}
	password, _ := u.User.Password()
	env := vars{"ENGINE": "mysql", "DB_HOST": u.Hostname(), "DB_PORT": cmp.Or(u.Port(), "3306"), "DB_NAME": strings.TrimPrefix(u.Path, "/"), "DB_USER": u.User.Username(), "DB_PASSWORD": password}
	if file := u.Query().Get("ssl_ca"); file != "" {
		ca, err := os.ReadFile(file)
		if err != nil {
			return nil, impossible("the platform database CA certificate can't be read")
		}
		env["DB_CA"] = string(ca)
	}
	if env["DB_HOST"] == "" || env["DB_NAME"] == "" || env["DB_USER"] == "" {
		return nil, incomplete
	}
	return env, nil
}

func (e *Engine) platformVars(ctx context.Context, r *store.PlatformBackup) (vars, error) {
	rules := keep(e.options().KeepPlatform)
	switch r.Trigger {
	case "export":
		if r.Snapshot.String == "" {
			return nil, impossible(nothingLeft)
		}
		return e.platformRepository(ctx, e.exportTo(PlatformExportKey(r)), vars{"MODE": "export", "KIND": "db", "SNAPSHOT": r.Snapshot.String})
	case "prune":
		return e.platformRepository(ctx, rules.vars(), vars{"MODE": "prune", "KIND": "db"})
	}
	db, err := e.platformDatabase()
	if err != nil {
		return nil, err
	}
	return e.platformRepository(ctx, rules.vars(), vars{"MODE": "backup", "KIND": "db", "TAG": r.Trigger}, db)
}

// PlatformExportKey is the object that a download of the platform's database is in.
func PlatformExportKey(r *store.PlatformBackup) string {
	return fmt.Sprintf("%splatform/%d.sql.gz", config.ExportPrefix, r.ID)
}

// BackUpPlatform queues a backup of the platform's database. It returns nil when there is one queued or running.
func (e *Engine) BackUpPlatform(ctx context.Context, trigger string, now store.Time) (run *store.PlatformBackup, err error) {
	err = e.DB.Locked(ctx, store.Locks{Platform: true}, func(tx *store.Tx) error {
		if r, err := store.OnePlatformBackup(ctx, tx, isActive+" AND `trigger` != 'export'"); r != nil || err != nil {
			return err
		}
		run = &store.PlatformBackup{Trigger: trigger, CreatedAt: now}
		return e.DB.AddPlatformBackup(ctx, tx, run)
	})
	return run, err
}

func (e *Engine) platformTick(ctx context.Context, now store.Time) error {
	if !e.PlatformOn() {
		return nil
	}
	o := e.options()
	going, err := store.PlatformBackups(ctx, e.DB, "status = 'running' ORDER BY id")
	if err != nil {
		return err
	}
	for _, r := range going {
		s, err := e.Runner.Status(ctx, Namespace, r.Job.String)
		if err != nil {
			logged("asking for a job of the platform", err, "run", r.ID)
			continue
		}
		if out, over := outcomeOf(s, r.StartedAt.Valid && now.Sub(r.StartedAt.Time) > o.Deadline+slack); over {
			if err := e.finishPlatform(ctx, r, now, out); err != nil {
				return err
			}
		}
	}
	last, err := store.OnePlatformBackup(ctx, e.DB, platformBackup+" ORDER BY id DESC")
	if err != nil {
		return err
	}
	wait := o.PlatformEvery
	if last != nil && last.Status == "failed" {
		wait = time.Hour
	}
	if last == nil || now.Sub(last.CreatedAt.Time) >= wait {
		if _, err := e.BackUpPlatform(ctx, "scheduled", now); err != nil {
			return err
		}
	}
	queued, err := store.PlatformBackups(ctx, e.DB, "status = 'queued' ORDER BY id")
	if err != nil {
		return err
	}
	for _, r := range queued {
		env, err := e.platformVars(ctx, r)
		why, cant := err.(impossible)
		if err != nil && !cant {
			return err
		}
		if !cant {
			j := &Job{Name: fmt.Sprintf("pbk-%d", r.ID), RunID: r.ID, Namespace: Namespace, Env: env, Deadline: o.Deadline}
			if r.Trigger == "export" {
				j.ScratchMiB = platformScratch
			}
			if err := e.Runner.Start(ctx, j); err == nil {
				r.Status, r.StartedAt, r.Job = "running", now, text(j.Name)
				if _, err := store.SavePlatformBackup(ctx, e.DB, r, "queued"); err != nil {
					return err
				}
				continue
			}
			logged("starting a job of the platform", err, "run", r.ID)
			why = notStarted
		}
		if err := e.finishPlatform(ctx, r, now, outcome{err: string(why)}); err != nil {
			return err
		}
	}
	return nil
}

// finishPlatform is finish for a run of the platform.
func (e *Engine) finishPlatform(ctx context.Context, r *store.PlatformBackup, now store.Time, o outcome) error {
	was, failure, gone := r.Status, "", false
	r.Finished, r.Status, r.Error = now, "succeeded", sql.NullString{}
	made := r.Trigger != "export" && r.Trigger != "prune"
	switch {
	case !o.ok:
		r.Status, r.Error = "failed", text(e.shown(o.err))
		failure = ": " + r.Error.String
	case r.Trigger == "export":
		r.Added = amount(o.result, "bytes")
	case made:
		r.Snapshot, r.Added = word(o.result, "snapshot_id"), amount(o.result, "bytes_added")
		fallthrough
	default:
		r.Repo = amount(o.result, "repo_bytes")
	}
	again := made && !o.ok && strings.Contains(o.err, retentionFailed)
	if again {
		r.Error.String += " (repository busy or locked; a clean-up run was queued)"
	}
	if err := e.DB.Tx(ctx, func(tx *store.Tx) error {
		if ok, err := store.SavePlatformBackup(ctx, tx, r, was); err != nil || !ok {
			gone = !ok
			return err
		}
		if again {
			if err := e.DB.AddPlatformBackup(ctx, tx, &store.PlatformBackup{Trigger: "prune", CreatedAt: now}); err != nil {
				return err
			}
		}
		return store.ForgetPlatformBackups(ctx, tx, platformKept, plus(now, -day))
	}); err != nil || gone {
		return err
	}
	if r.Job.Valid {
		logged("removing a job of the platform", e.Runner.Cleanup(ctx, Namespace, r.Job.String), "run", r.ID)
	}
	action, detail := map[string]string{"prune": "prune", "export": "export_"}[r.Trigger], fmt.Sprintf("run=%d", r.ID)
	good, bad := "succeeded", "failed"
	switch r.Trigger {
	case "prune":
		good, bad = "d", "_failed"
	case "export":
		detail = fmt.Sprintf("export=%d", r.ID)
	default:
		detail += " trigger=" + r.Trigger
	}
	if o.ok {
		action += good
	} else {
		action += bad
	}
	e.DB.Audit(ctx, nil, "system", "platform_backup."+action, "platform", "db", detail+failure)
	return nil
}

// PlatformExportFor is how long an administrator can get a download of the platform's database.
const PlatformExportFor = 15 * time.Minute

// PlatformExportState is ExportState for a download of the platform's database.
func PlatformExportState(r *store.PlatformBackup, now time.Time) string {
	if r.Status != "succeeded" {
		return r.Status
	}
	if !now.Before(PlatformExportUntil(r)) {
		return "expired"
	}
	return "ready"
}

// PlatformExportUntil is when a finished one isn't available anymore.
func PlatformExportUntil(r *store.PlatformBackup) time.Time {
	at := r.Finished
	if !at.Valid {
		at = r.CreatedAt
	}
	return at.Add(PlatformExportFor)
}

// ExportPlatform queues a download of a backup of the platform's database, for one administrator only.
func (e *Engine) ExportPlatform(ctx context.Context, src *store.PlatformBackup, admin int64, now store.Time) (run *store.PlatformBackup, made bool, err error) {
	if !e.PlatformOn() || !e.options().ExportsSafe() {
		return nil, false, refuse(503, "Downloads aren't available right now.")
	}
	if src.Trigger == "export" || src.Status != "succeeded" || src.Snapshot.String == "" {
		return nil, false, refuse(422, "That backup run didn't finish successfully, so there is nothing to download.")
	}
	ctx = e.Settings.Hold(ctx)
	most := e.Settings.Int(ctx, "backup_export_max_per_hour")
	err = e.DB.Locked(ctx, store.Locks{Platform: true}, func(tx *store.Tx) error {
		all, err := store.PlatformBackups(ctx, tx, "`trigger` = 'export' ORDER BY id DESC")
		if err != nil {
			return err
		}
		for _, x := range all {
			if state := PlatformExportState(x, now.Time); x.By == number(admin) && x.Snapshot == src.Snapshot && (active(state) || state == "ready") {
				run = x
				return nil
			}
		}
		var recent []time.Time
		for _, x := range all {
			if active(x.Status) {
				return refuse(409, "Another platform download is being prepared. Wait for it to finish.")
			}
			if x.Status != "failed" && now.Sub(x.CreatedAt.Time) < time.Hour {
				recent = append(recent, x.CreatedAt.Time)
			}
		}
		if len(recent) >= most {
			slices.SortFunc(recent, time.Time.Compare)
			wait := waitFor(recent, most, time.Hour, now)
			return &Refusal{429, fmt.Sprintf("%d platform download%s per hour is the limit (failed ones don't count). Try again in %d minutes.", most, many(most), max(1, wait/60)), wait}
		}
		made, run = true, &store.PlatformBackup{Trigger: "export", CreatedAt: now, Snapshot: src.Snapshot, By: number(admin)}
		return e.DB.AddPlatformBackup(ctx, tx, run)
	})
	return run, made && err == nil, err
}
