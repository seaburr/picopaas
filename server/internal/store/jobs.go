package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// Scheduled jobs of apps, and commands that run once.

// Command is a JSON column with a program and its arguments.
type Command []string

func (c *Command) Scan(src any) error {
	var raw []byte
	switch x := src.(type) {
	case []byte:
		raw = x
	case string:
		raw = []byte(x)
	}
	return json.Unmarshal(raw, c)
}

func jsonList(list []string) (string, error) {
	b, err := pyjson.Marshal(list, pyjson.Default)
	return string(b), err
}

// Job is a command that an app runs on a schedule.
type Job struct {
	ID, AppID      int64
	Name, Schedule string
	Command        Command
	Enabled, Gone  bool           // Gone: deleted, but maybe still in the cluster
	Applied        sql.NullString // the hash of its manifest in the cluster
	CreatedAt      Time
}

const jobCols = "id, app_id, name, schedule, command, enabled, pending_delete, applied_hash, created_at"

func (j *Job) fields() []any {
	return []any{&j.ID, &j.AppID, &j.Name, &j.Schedule, &j.Command, &j.Enabled, &j.Gone, &j.Applied, &j.CreatedAt}
}

// Jobs returns an app's jobs, with those that are gone.
func Jobs(ctx context.Context, q Q, appID int64) ([]*Job, error) {
	return List(ctx, q, (*Job).fields, "SELECT "+jobCols+" FROM app_jobs WHERE app_id = ? ORDER BY id", appID)
}

// AddJob returns false when the app has as many jobs as it may have. A name that is taken is an integrity error.
func (db *DB) AddJob(ctx context.Context, j *Job, by int64, most int) (ok bool, err error) {
	command, err := jsonList(j.Command)
	if err != nil {
		return false, err
	}
	err = db.Locked(ctx, Locks{App: j.AppID}, func(tx *Tx) error {
		n, err := Count(ctx, tx, "SELECT COUNT(*) FROM app_jobs WHERE app_id = ?", j.AppID)
		if err != nil || n >= most {
			return err
		}
		ok = true
		j.ID, err = db.Insert(ctx, tx, "INSERT INTO app_jobs (app_id, name, schedule, command, enabled, pending_delete, source, created_by, created_at) "+
			"VALUES (?, ?, ?, ?, ?, FALSE, 'user', ?, ?)", j.AppID, j.Name, j.Schedule, command, j.Enabled, by, Now())
		return err
	})
	return ok, err
}

// JobChange has what to change of a job; nil stays as it is.
type JobChange struct {
	Schedule *string
	Command  []string
	Enabled  *bool
}

// ChangeJob returns false when the job is gone by now.
func (db *DB) ChangeJob(ctx context.Context, id int64, c JobChange) (ok bool, err error) {
	var command any
	if c.Command != nil {
		if command, err = jsonList(c.Command); err != nil {
			return false, err
		}
	}
	err = db.Tx(ctx, func(tx *Tx) error {
		if c.Schedule != nil {
			if _, err := tx.ExecContext(ctx, "UPDATE app_jobs SET schedule = ? WHERE id = ?", *c.Schedule, id); err != nil {
				return err
			}
		}
		if command != nil {
			if _, err := tx.ExecContext(ctx, "UPDATE app_jobs SET command = ? WHERE id = ?", command, id); err != nil {
				return err
			}
		}
		if c.Enabled != nil {
			if _, err := tx.ExecContext(ctx, "UPDATE app_jobs SET enabled = ? WHERE id = ?", *c.Enabled, id); err != nil {
				return err
			}
		}
		n, err := Count(ctx, tx, "SELECT COUNT(*) FROM app_jobs WHERE id = ? AND pending_delete = FALSE", id)
		ok = n > 0
		return err
	})
	return ok, err
}

// DropJob marks a job as gone. RemoveJobs deletes the rows once the cluster doesn't have them either.
func DropJob(ctx context.Context, q Q, id int64) error {
	_, err := q.ExecContext(ctx, "UPDATE app_jobs SET pending_delete = TRUE WHERE id = ?", id)
	return err
}

func RemoveJobs(ctx context.Context, q Q, ids []int64) error {
	in, args := In(ids)
	_, err := q.ExecContext(ctx, "DELETE FROM app_jobs WHERE pending_delete = TRUE AND id IN "+in, args...)
	return err
}

// JobApplied notes what the cluster has. It returns false when the job was deleted while that was applied.
func JobApplied(ctx context.Context, q Q, id int64, hash string) (bool, error) {
	return one(q.ExecContext(ctx, "UPDATE app_jobs SET applied_hash = ? WHERE id = ? AND pending_delete = FALSE", hash, id))
}

// AppsWithJobs returns the apps that the cluster may have scheduled jobs or runs of.
func AppsWithJobs(ctx context.Context, q Q) ([]*App, error) {
	return Apps(ctx, q, "status IN ('running', 'sleeping', 'suspended', 'error') AND (id IN (SELECT app_id FROM app_jobs) OR "+
		"id IN (SELECT app_id FROM app_runs WHERE active_slot IS NOT NULL)) ORDER BY id")
}

// Requota has the next sweep apply an app again, because its quota was changed on the way.
func Requota(ctx context.Context, q Q, appID int64) error {
	_, err := q.ExecContext(ctx, "UPDATE apps SET rendered_hash = NULL WHERE id = ?", appID)
	return err
}

// Run is a command that an app runs once.
type Run struct {
	ID, AppID, Timeout int64 // seconds
	Command            Command
	Active             bool
	StopReason, Reason sql.NullString // why the platform stopped it; why it failed
	ExitCode           sql.NullInt64
	CreatedAt          Time
}

const runsOf = "SELECT id, app_id, deadline_seconds, command, active_slot IS NOT NULL, stop_reason, result_reason, exit_code, created_at FROM app_runs WHERE "

func (r *Run) fields() []any {
	return []any{&r.ID, &r.AppID, &r.Timeout, &r.Command, &r.Active, &r.StopReason, &r.Reason, &r.ExitCode, &r.CreatedAt}
}

// Runs returns the last runs of an app, the newest first.
func Runs(ctx context.Context, q Q, appID int64, most int) ([]*Run, error) {
	return List(ctx, q, (*Run).fields, runsOf+"app_id = ? ORDER BY id DESC LIMIT ?", appID, most)
}

// ActiveRuns returns all runs that haven't ended as far as we know.
func ActiveRuns(ctx context.Context, q Q) ([]*Run, error) {
	return List(ctx, q, (*Run).fields, runsOf+"active_slot IS NOT NULL ORDER BY id")
}

// FindRun returns nil when the app has no such run.
func FindRun(ctx context.Context, q Q, appID, id int64) (*Run, error) {
	r := &Run{}
	return none(r, q.QueryRowContext(ctx, runsOf+"id = ? AND app_id = ?", id, appID).Scan(r.fields()...))
}

func RunsSince(ctx context.Context, q Q, appID int64, since Time) (int, error) {
	return Count(ctx, q, "SELECT COUNT(*) FROM app_runs WHERE app_id = ? AND created_at >= ?", appID, since)
}

// AddRun returns false when the platform has as many active runs as it may have. An app has one at a time, or it is an
// integrity error.
func (db *DB) AddRun(ctx context.Context, r *Run, by int64, most int) (ok bool, err error) {
	command, err := jsonList(r.Command)
	if err != nil {
		return false, err
	}
	err = db.Locked(ctx, Locks{Platform: true}, func(tx *Tx) error {
		n, err := Count(ctx, tx, "SELECT COUNT(*) FROM app_runs WHERE active_slot IS NOT NULL")
		if err != nil || n >= most {
			return err
		}
		ok = true
		r.ID, err = db.Insert(ctx, tx, "INSERT INTO app_runs (app_id, command, deadline_seconds, active_slot, created_by, created_at) VALUES (?, ?, ?, 1, ?, ?)",
			r.AppID, command, r.Timeout, by, Now())
		return err
	})
	return ok, err
}

// EndRun notes that a run is over, so the app may start the next one. What is already known about it stays.
func EndRun(ctx context.Context, q Q, r *Run) error {
	_, err := q.ExecContext(ctx, "UPDATE app_runs SET active_slot = NULL, stop_reason = COALESCE(stop_reason, ?), result_reason = COALESCE(result_reason, ?), "+
		"exit_code = COALESCE(exit_code, ?) WHERE id = ?", r.StopReason, r.Reason, r.ExitCode, r.ID)
	return err
}

// StopRuns ends all active runs of an app.
func StopRuns(ctx context.Context, q Q, appID int64, why string) error {
	_, err := q.ExecContext(ctx, "UPDATE app_runs SET active_slot = NULL, stop_reason = ? WHERE app_id = ? AND active_slot IS NOT NULL", why, appID)
	return err
}

// ForgetRuns keeps an app's last runs and deletes the others.
func ForgetRuns(ctx context.Context, q Q, appID int64, keep int) error {
	last, err := Runs(ctx, q, appID, keep)
	if err != nil || len(last) < keep {
		return err
	}
	_, err = q.ExecContext(ctx, "DELETE FROM app_runs WHERE app_id = ? AND id < ? AND active_slot IS NULL", appID, last[len(last)-1].ID)
	return err
}

// Sleep stops an app until Wake; both return false when there is nothing to do, or the app was suspended or deleted. Waking
// keeps the count of failed deploys, which would otherwise start over and over (K235).
func Sleep(ctx context.Context, q Q, id int64) (bool, error) {
	return one(q.ExecContext(ctx, "UPDATE apps SET sleeping = TRUE, slept_at = ?, "+Requeue+", status_detail = NULL, status_reason = NULL, deploying_since = NULL "+
		"WHERE id = ? AND sleeping = FALSE AND status != 'suspended' AND deleted_at IS NULL", Now(), id))
}

func Wake(ctx context.Context, q Q, id int64) (bool, error) {
	return one(q.ExecContext(ctx, "UPDATE apps SET sleeping = FALSE, slept_at = NULL, status = 'pending', status_detail = NULL, status_reason = NULL, "+
		"deploying_since = NULL WHERE id = ? AND sleeping = TRUE AND status != 'suspended' AND deleted_at IS NULL", id))
}

// NeedsRoom is WithJobs for one app.
func NeedsRoom(ctx context.Context, q Q, appID int64) (bool, error) {
	n, err := Count(ctx, q, "SELECT (SELECT COUNT(*) FROM app_jobs WHERE app_id = ? AND enabled = TRUE AND pending_delete = FALSE) + "+
		"(SELECT COUNT(*) FROM app_runs WHERE app_id = ? AND active_slot IS NOT NULL)", appID, appID)
	return n > 0, err
}

// HandMadeJobs are the names of the jobs of an app that a person made, not Kaisen.
func HandMadeJobs(ctx context.Context, q Q, app int64) ([]string, error) {
	rows, err := List(ctx, q, func(s *string) []any { return []any{s} }, "SELECT name FROM app_jobs WHERE app_id = ? AND source = 'user' AND pending_delete = FALSE", app)
	out := make([]string, len(rows))
	for i, s := range rows {
		out[i] = *s
	}
	return out, err
}

// DeclareJobs makes the jobs that Kaisen has in an app these ones. The reconciler brings them to the cluster.
func (db *DB) DeclareJobs(ctx context.Context, tx *Tx, app int64, want []Job) error {
	have, err := List(ctx, tx, func(s *string) []any { return []any{s} }, "SELECT name FROM app_jobs WHERE app_id = ? AND source = 'kaisen'", app)
	if err != nil {
		return err
	}
	for _, name := range have {
		if !slices.ContainsFunc(want, func(j Job) bool { return j.Name == *name }) {
			if _, err := tx.ExecContext(ctx, "UPDATE app_jobs SET pending_delete = TRUE WHERE app_id = ? AND name = ? AND source = 'kaisen'", app, *name); err != nil {
				return err
			}
		}
	}
	for _, j := range want {
		command, err := jsonList(j.Command)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(have, func(name *string) bool { return *name == j.Name }) { // one that was to go comes back
			_, err = tx.ExecContext(ctx, "UPDATE app_jobs SET schedule = ?, command = ?, pending_delete = FALSE WHERE app_id = ? AND name = ? AND source = 'kaisen'", j.Schedule, command, app, j.Name)
		} else {
			_, err = db.Insert(ctx, tx, "INSERT INTO app_jobs (app_id, name, schedule, command, enabled, pending_delete, source, created_at) VALUES (?, ?, ?, ?, TRUE, FALSE, 'kaisen', ?)", app, j.Name, j.Schedule, command, Now())
		}
		if err != nil {
			return err
		}
	}
	return nil
}
