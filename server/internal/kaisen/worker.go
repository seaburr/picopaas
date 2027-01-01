package kaisen

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sync/atomic"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/safely"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
)

// The worker: it does the queued runs, one step at a time. It is a process of its own, so that a long answer of the model can't
// hold up the API, and it has no access to the cluster. Ports of app/kaisen/worker.py and watchdog.py.

const (
	workerLock = "picopaas-kaisen-worker" // the Python worker's: the two never both work
	busyPause  = 500 * time.Millisecond
	idlePause  = 2 * time.Second
	beatEvery  = 30 * time.Second
	watchEvery = 5 * time.Second
	eventDays  = 90
	trimEvery  = time.Hour
	heartbeat  = "/tmp/kaisen-worker-heartbeat"
	hangMargin = 2 * time.Minute // longer than a run may hang, and the pod gets a new one
)

// Worker does the runs of builds. All but the last five fields are needed.
type Worker struct {
	Config   *config.Config
	Settings *settings.Settings
	DB       *store.DB
	Box      *fernet.Box
	Model    Model
	GitHub   GitHub
	Previews Previews
	Registry func() Registry // a new one for every check
	// Deploy brings a build's app up to date and reports whether that changed anything.
	Deploy func(ctx context.Context, b *Build) (app int64, changed bool, err error)

	Now       func() time.Time
	Sleep     func(ctx context.Context, d time.Duration) error
	Heartbeat string // a file that shows that the worker is alive
	Watch     time.Duration
	Wait      time.Duration // for a preview to answer

	lock   *store.Lock
	seen   atomic.Int64 // when something happened last
	going  atomic.Bool  // it shuts down
	trimAt time.Time
	lookAt time.Time
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Worker) sleep(ctx context.Context, d time.Duration) error {
	w.bump()
	if w.Sleep != nil {
		return w.Sleep(ctx, d)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (w *Worker) bump()         { w.seen.Store(time.Now().UnixNano()) }
func (w *Worker) leaving() bool { return w.going.Load() }

// leads reports whether this worker is the one that works.
func (w *Worker) leads(ctx context.Context) bool { return w.lock != nil && w.lock.Held(ctx) }

func (w *Worker) takeLock(ctx context.Context) (bool, error) {
	if w.leads(ctx) {
		return true, nil
	}
	if w.lock != nil {
		w.lock.Release()
		w.lock = nil
	}
	var err error
	w.lock, err = w.DB.TryLock(ctx, workerLock)
	return w.lock != nil, err
}

// settings are those of a build's project, and a mask for all that it keeps secret.
func (w *Worker) settings(ctx context.Context, q store.Q, b *Build) (*Settings, *Mask, error) {
	p, err := store.LiveProject(ctx, q, b.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	if p == nil {
		return nil, nil, errGone
	}
	set, err := LoadSettings(ctx, q, w.Box, p)
	if err != nil {
		return nil, nil, err
	}
	all, err := MaskFor(ctx, q, w.Box, set, []string{w.Config.SecretKey, w.Config.FernetKey}, b)
	return set, all[b.ID], err
}

// Run works until ctx ends. It then lets a turn that has begun come to its end, for as long as grace.
func (w *Worker) Run(ctx context.Context, grace time.Duration) {
	work, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	defer context.AfterFunc(ctx, func() {
		w.going.Store(true)
		time.AfterFunc(grace, stop)
	})()
	defer func() {
		if w.lock != nil {
			w.lock.Release()
		}
	}()
	w.bump()
	w.beat()
	beats := time.NewTicker(beatEvery)
	defer beats.Stop()
	go func() { // also while the model takes its time
		for {
			select {
			case <-work.Done():
				return
			case <-beats.C:
				w.beat()
			}
		}
	}()
	for ctx.Err() == nil {
		pause := idlePause
		if w.Pass(work) {
			pause = busyPause
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

// beat touches the file that the pod's probe looks at, unless the loop has stopped getting anywhere.
func (w *Worker) beat() {
	if idle := time.Since(time.Unix(0, w.seen.Load())); idle > w.Config.Patience.Hang+hangMargin {
		slog.Error("the worker's loop has made no progress; it doesn't say that it's alive", "for", idle.Round(time.Second))
		return
	}
	path := cmp.Or(w.Heartbeat, heartbeat)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		err = errors.Join(f.Close(), os.Chtimes(path, time.Time{}, time.Now()))
	}
	if err != nil {
		slog.Warn("the heartbeat file can't be written", "path", path, "error", err)
	}
}

// LastBeat is when a worker last said that it's alive. An empty path is the usual one.
func LastBeat(path string) (time.Time, error) {
	info, err := os.Stat(cmp.Or(path, heartbeat))
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

// Pass does a step and whatever else is due. It reports whether there was a run.
func (w *Worker) Pass(ctx context.Context) (busy bool) {
	w.bump()
	w.beat()
	if now := w.now(); now.Sub(w.lookAt) >= beatEvery {
		w.lookAt = now
		if err := Sweep(ctx, w.DB, w.Config.Patience, now); err != nil {
			slog.Error("runs that hang can't be found", "error", err)
		}
	}
	err := safely.Do(func() (err error) {
		busy, err = w.Step(ctx)
		return err
	})
	if err != nil && ctx.Err() == nil {
		slog.Error("a step failed", "error", err)
		busy = false
	}
	if now := w.now(); now.Sub(w.trimAt) >= trimEvery {
		w.trimAt = now
		if err := Trim(ctx, w.DB, now); err != nil {
			slog.Error("old transcripts can't be removed", "error", err)
		}
	}
	return busy
}

// Step does one step of the oldest run and what follows when that finishes it. It reports whether there was a run.
func (w *Worker) Step(ctx context.Context) (bool, error) {
	if ok, err := w.takeLock(ctx); err != nil || !ok {
		return false, err
	}
	ids, err := store.List(ctx, w.DB, func(id *int64) []any { return []any{id} }, "SELECT id FROM kaisen_runs WHERE status IN ('queued', 'running') ORDER BY id LIMIT 1")
	if err != nil || len(ids) == 0 {
		return false, err
	}
	r, err := RunByID(ctx, w.DB, *ids[0])
	if err != nil || r == nil {
		return true, err
	}
	b, err := BuildByID(ctx, w.DB, r.BuildID)
	if err != nil {
		return true, err
	}
	if b.DeletedAt.Valid {
		return true, w.DB.LockProjects(ctx, []int64{b.ProjectID}, func(tx *store.Tx) error {
			if _, err := tx.ExecContext(ctx, "UPDATE kaisen_runs SET status = 'stopped', finished_at = ? WHERE id = ? AND status IN ('queued', 'running')", store.At(w.now()), r.ID); err != nil {
				return err
			}
			return mirror(ctx, tx, b.ID, "stopped")
		})
	}
	s := &step{w: w, run: r.ID, build: b.ID, project: b.ProjectID, attempt: r.Attempt, answers: r.Mode == discuss, started: w.now()}
	if err := w.watch(ctx, s); err != nil {
		return true, err
	}
	if s.done && !s.answers && w.leads(ctx) {
		return true, errors.Join(w.deployAfter(ctx, r.ID, b), w.pushAfter(ctx, r.ID, b))
	}
	return true, nil
}

// watch runs a step and ends it when somebody has taken the run away from it.
func (w *Worker) watch(ctx context.Context, s *step) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	every := w.Watch
	if every == 0 {
		every = watchEvery
	}
	look := time.NewTicker(every)
	defer look.Stop()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-look.C:
				var attempt int
				if err := w.DB.QueryRowContext(ctx, "SELECT attempt FROM kaisen_runs WHERE id = ?", s.run).Scan(&attempt); err == nil && attempt != s.attempt {
					stop(errGone)
				}
			}
		}
	}()
	err := s.do(ctx)
	if errors.Is(context.Cause(ctx), errGone) {
		return nil
	}
	return err
}

// hung gives a run that got stuck to a new attempt, a few times, and then ends it. Whoever finds out first does this.
func (w *Worker) hung(ctx context.Context, run, project int64, attempt int, why string) error {
	return hung(ctx, w.DB, w.Config.Patience, run, project, attempt, why, w.now())
}

func hung(ctx context.Context, db *store.DB, p config.Patience, run, project int64, attempt int, why string, now time.Time) error {
	return db.LockProjects(ctx, []int64{project}, func(tx *store.Tx) error {
		r, err := RunByID(ctx, tx, run)
		if err != nil || r == nil || r.Attempt != attempt || r.Status != "running" {
			return err
		}
		r.HangRetries++
		if _, err := tx.ExecContext(ctx, "UPDATE kaisen_runs SET attempt = attempt + 1, hang_retries = ? WHERE id = ?", r.HangRetries, run); err != nil {
			return err
		}
		if r.HangRetries > p.Retries {
			slog.Warn("a run hangs again and is given up", "run", run, "times", r.HangRetries)
			return r.end(ctx, db, tx, &halt{"error", "error", fmt.Sprintf("Hung %d times; Resume to retry.", r.HangRetries), "hung"}, now)
		}
		slog.Warn("a run was interrupted and will be tried again", "run", run, "why", why)
		if _, err := tx.ExecContext(ctx, "UPDATE kaisen_runs SET status = 'queued', last_progress_at = NULL, error = NULL WHERE id = ?", run); err != nil {
			return err
		}
		if err := mirror(ctx, tx, r.BuildID, "queued"); err != nil {
			return err
		}
		return Tell(ctx, db, tx, r.BuildID, sql.NullInt64{Int64: run, Valid: true}, "hang", fmt.Sprintf("%s; interrupted, retrying (%d/%d).", why, r.HangRetries, p.Retries), "closed")
	})
}

// Sweep looks for runs without a sign of life. The API's reconciler does that too: the worker may be what hangs.
func Sweep(ctx context.Context, db *store.DB, p config.Patience, now time.Time) error {
	type run struct {
		id, project int64
		attempt     int
		seen        store.Time
	}
	all, err := store.List(ctx, db, func(r *run) []any { return []any{&r.id, &r.attempt, &r.project, &r.seen} },
		"SELECT r.id, r.attempt, b.project_id, COALESCE(r.last_progress_at, r.created_at) FROM kaisen_runs r JOIN kaisen_builds b ON b.id = r.build_id "+
			"WHERE r.status = 'running' AND COALESCE(r.last_progress_at, r.created_at) < ?", store.At(now.Add(-p.Hang)))
	for _, r := range all {
		minutes := max(1, int(math.RoundToEven(now.UTC().Sub(r.seen.Time).Minutes())))
		err = errors.Join(err, hung(ctx, db, p, r.id, r.project, r.attempt, fmt.Sprintf("No progress for %d min", minutes), now))
	}
	return err
}

// Trim forgets old conversations and old costs.
func Trim(ctx context.Context, db *store.DB, now time.Time) error {
	_, err1 := db.ExecContext(ctx, "UPDATE kaisen_runs SET messages = '[]', pending = NULL WHERE finished_at < ? AND status IN ('done', 'stopped', 'error')", ago(now, transcriptDays))
	_, err2 := db.ExecContext(ctx, "DELETE FROM kaisen_events WHERE `at` < ?", ago(now, eventDays))
	return errors.Join(err1, err2)
}

func (w *Worker) tell(ctx context.Context, b *Build, run int64, kind, text string) error {
	return Tell(ctx, w.DB, w.DB, b.ID, sql.NullInt64{Int64: run, Valid: true}, kind, text, "open")
}

// allowed reports whether a finished run may still deploy or push, and why not.
func (w *Worker) allowed(ctx context.Context, run int64, b *Build) (why string, err error) {
	r, err := RunByID(ctx, w.DB, run)
	if err != nil {
		return "", err
	}
	var h *halt
	if err := gone(ctx, w.DB, b, r.starter(b)); errors.As(err, &h) {
		return h.text, nil
	} else if err != nil {
		return "", err
	}
	return "", nil
}

// deployAfter makes sure that the preview has what the run finished with, and tells how it does.
func (w *Worker) deployAfter(ctx context.Context, run int64, b *Build) error {
	b, err := BuildByID(ctx, w.DB, b.ID)
	if err != nil || b == nil || b.DeletedAt.Valid {
		return err
	}
	if why, err := w.allowed(ctx, run, b); err != nil {
		return err
	} else if why != "" {
		return w.tell(ctx, b, run, "deploy", "Preview not deployed: "+why)
	}
	_, hide, err := w.settings(ctx, w.DB, b)
	if err != nil {
		return err
	}
	app, _, err := w.Deploy(ctx, b)
	var no *DeployError
	if errors.As(err, &no) {
		return w.tell(ctx, b, run, "deploy", hide.Hide("Automatic preview deploy failed: "+no.Text))
	}
	if err != nil {
		return err
	}
	_, seen, err := w.observe(ctx, b, app, hide)
	if err != nil {
		return err
	}
	if err := w.DB.LockProjects(ctx, []int64{b.ProjectID}, func(tx *store.Tx) error {
		now, err := BuildByID(ctx, tx, b.ID)
		if err != nil {
			return err
		}
		return now.RecordTests(ctx, tx, seen.logs, w.now())
	}); err != nil {
		return err
	}
	text := "Preview deployed but not healthy yet: "
	if seen.ok {
		text = "Preview deployed: "
	}
	return w.tell(ctx, b, run, "deploy", hide.Hide(text+seen.text))
}

// pushAfter pushes the files if the build's output settings say so.
func (w *Worker) pushAfter(ctx context.Context, run int64, b *Build) error {
	b, err := BuildByID(ctx, w.DB, b.ID)
	if err != nil || b == nil || b.DeletedAt.Valid || b.Status == Moved || !w.leads(ctx) {
		return err
	}
	set, hide, err := w.settings(ctx, w.DB, b)
	if err != nil {
		return err
	}
	o := &b.Output
	token := o.TokenFor(set, w.Box)
	if o.Mode != "github" || o.Repo == "" || token == "" || !o.PushDone {
		return nil
	}
	if why, err := w.allowed(ctx, run, b); err != nil || why != "" {
		return err
	}
	pushed, err := PushFiles(ctx, w.DB, w.GitHub, b, token, hide)
	text := pushed.Say()
	var no *GitHubError
	switch {
	case errors.As(err, &no) && no.Code == EditedOutside:
		r, e := RunByID(ctx, w.DB, run)
		if e == nil {
			text, e = noticed(ctx, w.DB, b, r.StartedBy, no)
		}
		text, err = "Not pushed. "+text, e
	case no != nil:
		text, err = "Automatic push failed: "+no.Text+". Fix the build's Output settings, then press Push on the build page.", nil
	}
	if err != nil {
		return err
	}
	return w.tell(ctx, b, run, "push", hide.Hide(text))
}
