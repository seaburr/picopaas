package reconciler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/cron"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Scheduled jobs and runs (app/jobs.py). Both are the app's own image with another command, in its namespace and with its
// limits. A request does this right away, and every pass does it again, in case the cluster didn't answer.

const (
	unlisted = 90 * time.Second // a new Job may not be there yet
	lateness = 15 * time.Second // after its time is up, for the cluster to say that a run has ended
)

// Asleep reports whether an app has no pods because someone wants it so. Its jobs don't run either.
func Asleep(a *store.App) bool {
	return a.Status == "suspended" || a.Status == "sleeping" || a.Sleeping
}

// jobApp is what the manifests of an app's jobs need to know about it.
func (r *Reconciler) jobApp(ctx context.Context, d *store.Deploy) *manifests.App {
	a := &manifests.App{ID: d.ID, Image: registry.Pin(d.Image, d.Digest.String), ImageRef: d.Image, Port: d.Port, Env: map[string]string{},
		Limits: r.limits.Effective(ctx, d.App), RunAs: d.RunAs}
	for _, e := range d.Env {
		a.Env[e.Key] = "" // the values are in the namespace's Secret
	}
	if b := d.Database; b != nil && d.WantDB {
		a.DBCA = b.Server.CA.String
	}
	login, err := r.login(d.Image, d.Logins)
	a.Private = login != nil || err != nil // the secret is in the namespace too
	return a
}

// syncAll brings the jobs of all apps into the cluster.
func (r *Reconciler) syncAll(ctx context.Context) error {
	apps, err := store.AppsWithJobs(ctx, r.db)
	if err != nil {
		return err
	}
	for _, a := range apps {
		r.try(ctx, a.ID, "syncing jobs", func() error { return r.SyncJobs(ctx, a.ID) })
	}
	active, err := store.ActiveRuns(ctx, r.db)
	if err != nil {
		return err
	}
	of := map[int64][]*store.Run{}
	for _, run := range active {
		of[run.AppID] = append(of[run.AppID], run)
	}
	for app, runs := range of {
		jobs, err := r.Jobs.Jobs(ctx, manifests.Name(app))
		if err == nil {
			_, err = r.Settle(ctx, runs, jobs)
		}
		r.note(ctx, app, "looking at runs", err)
	}
	return nil
}

// SyncJobs makes the scheduled jobs of an app's namespace the ones that the database has.
func (r *Reconciler) SyncJobs(ctx context.Context, id int64) error {
	ns := manifests.Name(id)
	// First the cluster, then the rows: a job that a request adds in between is then only applied twice, not deleted.
	there, err := r.Jobs.CronJobs(ctx, ns)
	if err != nil {
		return err
	}
	d, err := r.load(ctx, id)
	if err != nil || d == nil {
		return err
	}
	jobs, err := store.Jobs(ctx, r.db, id)
	if err != nil {
		return err
	}
	a := r.jobApp(ctx, d)
	var gone []int64
	wanted := map[string]bool{}
	for _, j := range jobs {
		if j.Gone {
			gone = append(gone, j.ID)
			continue
		}
		if _, err := cron.Parse(j.Schedule); err != nil { // the others can still run
			slog.Warn("a stored schedule is invalid", "app", id, "job", j.ID, "err", err)
			continue
		}
		name := manifests.CronJobName(j.ID)
		wanted[name] = true
		if err := r.applyJob(ctx, a, j, Asleep(d.App), slices.ContainsFunc(there, func(c kube.CronJob) bool { return c.Name == name })); err != nil {
			return err
		}
	}
	for _, c := range there {
		if !wanted[c.Name] {
			if err := r.Jobs.Delete(ctx, "CronJob", ns, c.Name); err != nil {
				return err
			}
		}
	}
	if Asleep(d.App) {
		if err := r.StopJobs(ctx, d.App); err != nil {
			return err
		}
	}
	if len(gone) == 0 {
		return nil
	}
	return store.RemoveJobs(ctx, r.db, gone)
}

func (r *Reconciler) applyJob(ctx context.Context, a *manifests.App, j *store.Job, asleep, there bool) error {
	c := manifests.CronJob{ID: j.ID, Name: j.Name, Schedule: cron.Effective(j.Schedule, a.ID, r.cfg.JobSpread), Command: j.Command, Suspended: asleep || !j.Enabled}
	m := c.Render(&r.cfg.Cluster, a)
	doc, err := pyjson.Marshal(m, pyjson.Sorted)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(doc)
	hash := hex.EncodeToString(sum[:])
	if there && j.Applied.String == hash {
		return nil
	}
	if err := r.Jobs.Apply(ctx, []any{m}); err != nil {
		return err
	}
	if ok, err := store.JobApplied(ctx, r.db, j.ID, hash); err != nil || ok {
		return err
	}
	// Deleted meanwhile, maybe by a process that has already looked. With its row gone, nobody would ever stop it.
	return r.Jobs.Delete(ctx, "CronJob", manifests.Name(a.ID), manifests.CronJobName(j.ID))
}

// StopJobs ends what an app's jobs are doing now, because the app sleeps or is suspended (K229).
func (r *Reconciler) StopJobs(ctx context.Context, a *store.App) error {
	ns, why := manifests.Name(a.ID), "stopped: app sleeping"
	if a.Status == "suspended" {
		why = "stopped: app suspended"
	}
	jobs, err := r.Jobs.Jobs(ctx, ns)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if active(j.Phase) {
			if err := r.Jobs.Delete(ctx, "Job", ns, j.Name); err != nil {
				return err
			}
		}
	}
	return store.StopRuns(ctx, r.db, a.ID, why)
}

// MakeRoom lets an app's namespace have a job's pod now, if it needs that: the room is only there while the app has jobs
// (K228). The next sweep renders everything again and takes it away when it isn't needed anymore.
func (r *Reconciler) MakeRoom(ctx context.Context, id int64) error {
	if needed, err := store.NeedsRoom(ctx, r.db, id); err != nil || !needed {
		return err
	}
	d, err := r.load(ctx, id)
	if err != nil || d == nil {
		return err
	}
	a := r.jobApp(ctx, d)
	a.JobPod, a.Replicas, a.Volume = true, d.Replicas, r.volume(d.App)
	if d.DomainStatus.String == "active" {
		a.CustomHost = d.Domain.String
	}
	if a.Volume != nil {
		if a.Replicas = 1; r.cfg.Work.VolumeBackups {
			a.Backup = &manifests.Endpoint{} // its address doesn't matter here
		}
	}
	if used, err := r.Jobs.UsedLimits(ctx, manifests.Name(id)); err == nil {
		a.Used = manifests.Used(used)
	}
	if err := r.Jobs.Apply(ctx, []any{manifests.Quota(a)}); err != nil {
		return err
	}
	return store.Requota(ctx, r.db, id)
}

// StartRun has the cluster run a command that was just stored.
func (r *Reconciler) StartRun(ctx context.Context, run *store.Run) error {
	if err := r.MakeRoom(ctx, run.AppID); err != nil {
		return err
	}
	d, err := r.load(ctx, run.AppID)
	if err != nil {
		return err
	}
	if d == nil || Asleep(d.App) {
		return errors.New("the app was stopped or deleted meanwhile")
	}
	return r.Jobs.Apply(ctx, []any{manifests.RunJob(&r.cfg.Cluster, r.jobApp(ctx, d), run.ID, run.Command, run.Timeout)})
}

// RunState is how a run is doing.
type RunState struct {
	Status, Reason    string // pending, running, succeeded, failed or expired: finished too long ago to know how
	ExitCode          sql.NullInt64
	Started, Finished time.Time
	late              bool
}

func active(phase string) bool { return phase == "pending" || phase == "running" }

// StateOf combines what is stored about a run with what the cluster says.
func StateOf(run *store.Run, jobs []kube.Job) RunState {
	if run.StopReason.String != "" { // its Job was deleted
		return RunState{Status: "failed", Reason: run.StopReason.String, ExitCode: run.ExitCode}
	}
	i := slices.IndexFunc(jobs, func(j kube.Job) bool { return j.Name == manifests.RunJobName(run.ID) })
	if i < 0 {
		switch {
		case run.ExitCode.Valid || run.Reason.String != "": // it failed, and its Job is gone by now
			return RunState{Status: "failed", Reason: run.Reason.String, ExitCode: run.ExitCode}
		case time.Since(run.CreatedAt.Time) < unlisted:
			return RunState{Status: "pending"}
		}
		return RunState{Status: "expired"}
	}
	j := jobs[i]
	since := j.Started
	if since.IsZero() {
		since = run.CreatedAt.Time
	}
	if active(j.Phase) && time.Since(since) > time.Duration(run.Timeout)*time.Second+lateness {
		return RunState{Status: "failed", Reason: "timed out", Started: j.Started, late: true}
	}
	s := RunState{Status: j.Phase, Reason: j.Reason, Started: j.Started, Finished: j.Finished}
	if j.ExitCode != nil {
		s.ExitCode = sql.NullInt64{Int64: *j.ExitCode, Valid: true}
	}
	return s
}

// Settle returns the states of an app's runs, and stores which of them have ended: then the app may start another one. It
// deletes a run that should have ended long ago.
func (r *Reconciler) Settle(ctx context.Context, runs []*store.Run, jobs []kube.Job) (map[int64]RunState, error) {
	out := map[int64]RunState{}
	for _, run := range runs {
		s := StateOf(run, jobs)
		out[run.ID] = s
		was := *run
		if s.late && run.Active {
			run.StopReason = text("timed out")
			if err := r.Jobs.Delete(ctx, "Job", manifests.Name(run.AppID), manifests.RunJobName(run.ID)); err != nil {
				slog.Warn("deleting a run that is over time failed", "run", run.ID, "err", err)
			}
		}
		if s.Status == "failed" {
			if !run.ExitCode.Valid {
				run.ExitCode = s.ExitCode
			}
			if run.Reason.String == "" {
				run.Reason = text(store.Cut(s.Reason, 120))
			}
		}
		if run.Active = run.Active && active(s.Status); run.Active != was.Active || run.ExitCode != was.ExitCode || run.Reason != was.Reason {
			if err := store.EndRun(ctx, r.db, run); err != nil {
				return nil, fmt.Errorf("run %d: %w", run.ID, err)
			}
		}
	}
	return out, nil
}

// Secrets returns the values of an app's env vars and credentials, the longest first. What can't be decrypted is left out.
func (r *Reconciler) Secrets(ctx context.Context, id int64) ([]string, error) {
	const shortest = 6 // characters; masking "true" or a port would only make logs unreadable
	d, err := r.load(ctx, id)
	if err != nil || d == nil {
		return nil, err
	}
	var out []string
	add := func(v string) {
		if len([]rune(v)) >= shortest {
			out = append(out, v)
		}
	}
	for _, e := range d.Env {
		if v, err := r.box.Decrypt(e.Token); err == nil {
			add(v)
		}
	}
	known, _ := r.references(d)
	for k, v := range known {
		if !strings.HasPrefix(k, "app.") {
			add(v)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return cmpLen(b, a) })
	return slices.Compact(out), nil
}

func cmpLen(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}
