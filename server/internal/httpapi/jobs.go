package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/cron"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/redact"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Scheduled jobs, commands that run once, and sleep and wake. Port of app/routers/jobs.py and app/routers/sleep.py. Only for
// members of the app's project, not for administrators: a command runs with the app's secrets.

const (
	jobNameMax, jobsShown                  = 40, 10 // characters; of the runs of a job
	commandArgs, commandArg, commandLength = 32, 1024, 4096
	runLogTail, runLogTailMax              = 200, 1000
	runLogBytes                            = 64 << 10

	noJob, noRun = "Job not found.", "Run not found."
	noCluster    = "Couldn't reach the cluster right now. Try again in a moment."
)

var jobName = regexp.MustCompile("^[a-z0-9]([a-z0-9-]*[a-z0-9])?$")

// checkCommand returns what is wrong with a program and its arguments, or "". There is no shell unless it names one.
func checkCommand(command []string) string {
	switch {
	case len(command) == 0:
		return "The command must be a non-empty list of arguments."
	case len(command) > commandArgs:
		return fmt.Sprintf("The command can have at most %d arguments.", commandArgs)
	}
	total := 0
	for _, a := range command {
		n := utf8.RuneCountInString(a)
		switch {
		case n == 0:
			return "Every argument must be a non-empty string."
		case n > commandArg:
			return fmt.Sprintf("An argument can be at most %d characters.", commandArg)
		case strings.Contains(a, "\x00"):
			return "Arguments can't contain NUL characters."
		}
		total += n
	}
	if total > commandLength {
		return fmt.Sprintf("The command can be at most %d characters in total.", commandLength)
	}
	return ""
}

func readCommand(m *pyval.Model, required bool) []string {
	command, ok := m.StrList("command", required, !required, 0)
	if !ok {
		return nil
	}
	if msg := checkCommand(command); msg != "" {
		m.Refuse("command", msg)
	}
	return command
}

func (s *Server) readSchedule(m *pyval.Model, required bool) *string {
	raw, ok := m.Str("schedule", pyval.Str{Required: required, Nullable: !required, Min: 1, Max: cron.Max})
	if !ok {
		return nil
	}
	schedule, err := cron.Validate(raw, s.cfg.JobMinMinutes)
	if err != nil {
		m.Refuse("schedule", err.Error())
	}
	return &schedule
}

// jobsApp finds an app for its members. write refuses a suspended one.
func (s *Server) jobsApp(r *request, id int64, write bool) (*store.App, error) {
	a, err := s.memberApp(r, id, notThere)
	if err == nil && write && a.Status == "suspended" {
		return nil, suspendedSo("its jobs can't be changed.")
	}
	return a, err
}

func (s *Server) job(ctx context.Context, app, id int64) (*store.Job, error) {
	jobs, err := store.Jobs(ctx, s.db, app)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(jobs, func(j *store.Job) bool { return j.ID == id && !j.Gone })
	if i < 0 {
		return nil, fail(404, noJob)
	}
	return jobs[i], nil
}

// onJob finds an app and one of its jobs, for the actions without a body.
func onJob(write bool, fn func(*Server, *request, *store.App, *store.Job) (*response, error)) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		id, e1 := r.id("app_id")
		job, e2 := r.id("job_id")
		if err := pyval.Join(e1, e2); err != nil {
			return nil, err
		}
		a, err := s.jobsApp(r, id, write)
		if err != nil {
			return nil, err
		}
		j, err := s.job(r.Context(), a.ID, job)
		if err != nil {
			return nil, err
		}
		return fn(s, r, a, j)
	}
}

func exitCode(code *int64) any {
	if code == nil {
		return nil
	}
	return *code
}

func firingOut(j *kube.Job) pyjson.Obj {
	return pyjson.Obj{{K: "name", V: j.Name}, {K: "status", V: j.Phase}, {K: "reason", V: orNull(j.Reason)}, {K: "exit_code", V: exitCode(j.ExitCode)},
		{K: "created_at", V: zulu(j.Created)}, {K: "started_at", V: zulu(j.Started)}, {K: "finished_at", V: zulu(j.Finished)}}
}

// firings are the runs of an app's scheduled jobs by job, the newest first. They are only informational: none when the
// cluster doesn't answer.
func (s *Server) firings(ctx context.Context, app int64) map[int64][]kube.Job {
	all, err := s.work.Jobs.Jobs(ctx, manifests.Name(app))
	if err != nil {
		slog.Warn("reading the history of jobs failed", "app", app, "err", err)
	}
	out := map[int64][]kube.Job{}
	for _, j := range all {
		if j.Kind == "cron" {
			out[j.Ref] = append(out[j.Ref], j)
		}
	}
	return out
}

func (s *Server) jobOut(a *store.App, j *store.Job, fired []kube.Job, all bool) pyjson.Obj {
	state := "active"
	switch {
	case !j.Enabled:
		state = "disabled"
	case reconciler.Asleep(a):
		state = "paused"
	}
	var last any
	if len(fired) > 0 {
		last = firingOut(&fired[0])
	}
	runs := []pyjson.Obj{}
	if all {
		for i := range fired[:min(len(fired), jobsShown)] {
			runs = append(runs, firingOut(&fired[i]))
		}
	}
	return pyjson.Obj{{K: "id", V: j.ID}, {K: "name", V: j.Name}, {K: "schedule", V: j.Schedule}, {K: "effective_schedule", V: cron.Effective(j.Schedule, a.ID, s.cfg.JobSpread)},
		{K: "command", V: []string(j.Command)}, {K: "enabled", V: j.Enabled}, {K: "state", V: state}, {K: "created_at", V: j.CreatedAt.JSON()},
		{K: "last_run", V: last}, {K: "runs", V: runs}}
}

// syncJobs brings an app's jobs into the cluster now. When that fails, the reconciler tries again.
func (s *Server) syncJobs(ctx context.Context, app int64, room bool) {
	if room {
		if err := s.work.MakeRoom(ctx, app); err != nil {
			slog.Warn("making room for jobs failed", "app", app, "err", err)
		}
	}
	if err := s.work.SyncJobs(ctx, app); err != nil {
		slog.Warn("applying jobs failed", "app", app, "err", err)
	}
}

func (s *Server) listJobs(r *request) (*response, error) {
	id, err := r.id("app_id")
	if err != nil {
		return nil, err
	}
	a, err := s.jobsApp(r, id, false)
	if err != nil {
		return nil, err
	}
	jobs, err := store.Jobs(r.Context(), s.db, a.ID)
	if err != nil {
		return nil, err
	}
	jobs = slices.DeleteFunc(jobs, func(j *store.Job) bool { return j.Gone })
	out := make([]pyjson.Obj, len(jobs))
	if len(jobs) > 0 {
		fired := s.firings(r.Context(), a.ID)
		for i, j := range jobs {
			out[i] = s.jobOut(a, j, fired[j.ID], false)
		}
	}
	return &response{status: 200, value: out}, nil
}

func (s *Server) createJob(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	j := &store.Job{}
	if e2 == nil {
		var ok bool
		if j.Name, ok = m.Str("name", pyval.Str{Required: true, Min: 1, Max: jobNameMax}); ok && !jobName.MatchString(j.Name) {
			m.Refuse("name", "The name can use lowercase letters, digits and hyphens, and must start and end with a letter or digit.")
		}
		if schedule := s.readSchedule(m, true); schedule != nil {
			j.Schedule = *schedule
		}
		j.Command = readCommand(m, true)
		if j.Enabled, ok = m.Bool("enabled", false, false); !ok {
			j.Enabled = true
		}
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.jobsApp(r, id, true)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	j.AppID = a.ID
	switch ok, err := s.db.AddJob(ctx, j, r.user.ID, s.cfg.JobsMax); {
	case store.IsIntegrity(err):
		return nil, fail(409, "This app already has a job with that name.")
	case err != nil:
		return nil, err
	case !ok:
		return nil, fail(409, fmt.Sprintf("An app can have at most %d scheduled jobs.", s.cfg.JobsMax))
	}
	s.db.Audit(ctx, r.user, "", "app.job.create", "app", a.ID, j.Name+": "+j.Schedule)
	s.syncJobs(ctx, a.ID, true)
	if j, err = s.job(ctx, a.ID, j.ID); err != nil {
		return nil, err
	}
	return &response{status: 201, value: s.jobOut(a, j, nil, false)}, nil
}

func (s *Server) getJob(r *request, a *store.App, j *store.Job) (*response, error) {
	return &response{status: 200, value: s.jobOut(a, j, s.firings(r.Context(), a.ID)[j.ID], true)}, nil
}

func (s *Server) changeJob(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	job, e2 := r.id("job_id")
	m, e3 := pyval.Body(r.body, r.sent)
	var c store.JobChange
	var sent []string
	if e3 == nil {
		c.Schedule, c.Command = s.readSchedule(m, false), readCommand(m, false)
		if on, ok := m.Bool("enabled", false, true); ok {
			c.Enabled = &on
		}
		for _, k := range []string{"command", "enabled", "schedule"} {
			if m.Has(k) {
				sent = append(sent, k)
			}
		}
		e3 = m.Done()
	}
	if err := pyval.Join(e1, e2, e3); err != nil {
		return nil, err
	}
	a, err := s.jobsApp(r, id, true)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	j, err := s.job(ctx, a.ID, job)
	if err != nil {
		return nil, err
	}
	if ok, err := s.db.ChangeJob(ctx, j.ID, c); err != nil {
		return nil, err
	} else if !ok {
		return nil, fail(404, noJob)
	}
	s.db.Audit(ctx, r.user, "", "app.job.update", "app", a.ID, j.Name+": "+strings.Join(sent, ","))
	s.syncJobs(ctx, a.ID, true)
	if j, err = s.job(ctx, a.ID, j.ID); err != nil {
		return nil, err
	}
	return s.getJob(r, a, j)
}

func (s *Server) deleteJob(r *request, a *store.App, j *store.Job) (*response, error) {
	ctx := r.Context()
	if err := store.DropJob(ctx, s.db, j.ID); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.job.delete", "app", a.ID, j.Name)
	s.syncJobs(ctx, a.ID, false)
	return &response{status: 204}, nil
}

// --- logs ---

// logsOf reads the parameters of the two log routes and finds the app.
func (s *Server) logsOf(r *request, param string) (a *store.App, id int64, tail int, err error) {
	app, e1 := r.id("app_id")
	id, e2 := r.id(param)
	m := pyval.Query(r.URL.RawQuery)
	n, sent := m.Int("tail", false, false, 1, runLogTailMax)
	if !sent {
		n = runLogTail
	}
	if err := pyval.Join(e1, e2, m.Done()); err != nil {
		return nil, 0, 0, err
	}
	a, err = s.jobsApp(r, app, false)
	return a, id, int(n), err
}

func logsOut(lines []string, truncated bool, note string) *response {
	return &response{status: 200, value: pyjson.Obj{{K: "lines", V: lines}, {K: "truncated", V: truncated}, {K: "note", V: orNull(note)}}}
}

func (s *Server) jobLogs(r *request) (*response, error) {
	a, id, tail, err := s.logsOf(r, "job_id")
	if err != nil {
		return nil, err
	}
	j, err := s.job(r.Context(), a.ID, id)
	if err != nil {
		return nil, err
	}
	fired := s.firings(r.Context(), a.ID)[j.ID]
	if len(fired) == 0 {
		return logsOut([]string{}, false, "This job hasn't run yet, or its last run is older than an hour."), nil
	}
	return s.logLines(r.Context(), a, fired[0].Name, tail)
}

func (s *Server) logLines(ctx context.Context, a *store.App, name string, tail int) (*response, error) {
	raw, err := s.work.Jobs.JobLogs(ctx, manifests.Name(a.ID), name, tail)
	if errors.Is(err, kube.ErrUnknown) {
		return logsOut([]string{}, false, "The run is gone (finished runs are removed after about an hour)."), nil
	}
	if err != nil {
		slog.Warn("reading a job's logs failed", "app", a.ID, "err", err)
		return nil, fail(502, "Couldn't read the logs right now. Try again in a moment.")
	}
	secrets, err := s.work.Secrets(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	lines, truncated := cleanLines(raw, secrets, tail)
	return logsOut(lines, truncated, ""), nil
}

// cleanLines masks secrets in the last lines and leaves out the oldest ones when they are too long together.
func cleanLines(raw, secrets []string, tail int) (lines []string, truncated bool) {
	if truncated = len(raw) > tail; truncated {
		raw = raw[len(raw)-tail:]
	}
	lines = make([]string, len(raw))
	size := 0
	for i := len(raw) - 1; i >= 0; i-- {
		line := raw[i]
		for _, v := range secrets {
			line = strings.ReplaceAll(line, v, redact.Mask)
		}
		lines[i] = redact.Line(line)
		if size += len(lines[i]) + 1; size > runLogBytes {
			return lines[i+1:], true
		}
	}
	return lines, truncated
}

// --- runs ---

func runOut(run *store.Run, st reconciler.RunState) pyjson.Obj {
	var code any
	if st.ExitCode.Valid {
		code = st.ExitCode.Int64
	}
	return pyjson.Obj{{K: "id", V: run.ID}, {K: "command", V: []string(run.Command)}, {K: "timeout_seconds", V: run.Timeout}, {K: "status", V: st.Status},
		{K: "reason", V: orNull(st.Reason)}, {K: "exit_code", V: code}, {K: "created_at", V: run.CreatedAt.JSON()}, {K: "started_at", V: zulu(st.Started)},
		{K: "finished_at", V: zulu(st.Finished)}}
}

func (s *Server) clusterJobs(ctx context.Context, app int64) ([]kube.Job, error) {
	jobs, err := s.work.Jobs.Jobs(ctx, manifests.Name(app))
	if err != nil {
		slog.Warn("reading runs failed", "app", app, "err", err)
		return nil, fail(502, noCluster)
	}
	return jobs, nil
}

func later(seconds, detail string) error {
	return &Error{Status: 429, Detail: detail, Header: map[string]string{"Retry-After": seconds}}
}

func (s *Server) createRun(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	run := &store.Run{Timeout: int64(s.cfg.Cluster.JobDeadline)}
	if e2 == nil {
		run.Command = readCommand(m, true)
		if n, ok := m.Int("timeout_seconds", false, true, 10, config.JobDeadlineMax); ok {
			run.Timeout = n
		}
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.jobsApp(r, id, true)
	if err != nil {
		return nil, err
	}
	if a.Status != "running" {
		return nil, fail(409, "The app has to be running to start a run (sleeping, suspended and deploying apps can't).")
	}
	ctx := r.Context()
	run.AppID = a.ID
	jobs, err := s.clusterJobs(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	last, err := store.Runs(ctx, s.db, a.ID, config.RunsKept)
	if err != nil {
		return nil, err
	}
	if _, err := s.work.Settle(ctx, slices.DeleteFunc(last, func(o *store.Run) bool { return !o.Active }), jobs); err != nil {
		return nil, err
	}
	today, err := store.RunsSince(ctx, s.db, a.ID, store.At(time.Now().Add(-24*time.Hour)))
	if err != nil {
		return nil, err
	}
	if today >= s.cfg.RunsPerDay {
		return nil, later("3600", fmt.Sprintf("An app can start %d runs per 24 hours. Try again later.", s.cfg.RunsPerDay))
	}
	switch ok, err := s.db.AddRun(ctx, run, r.user.ID, s.cfg.RunsMaxActive); {
	case store.IsIntegrity(err):
		return nil, fail(409, "A run is already in progress for this app. Wait for it to finish.")
	case err != nil:
		return nil, err
	case !ok:
		return nil, later("60", "The platform is running as many one-off runs as it can right now. Try again in a minute or two.")
	}
	if err := s.work.StartRun(ctx, run); err != nil {
		slog.Warn("starting a run failed", "app", a.ID, "run", run.ID, "err", err)
		// not with the request's context: a client that left must not leave the app's only place for a run taken
		if err := store.EndRun(context.WithoutCancel(ctx), s.db, run); err != nil {
			return nil, err
		}
		return nil, fail(502, "Couldn't start the run right now. Try again in a moment.")
	}
	s.db.Audit(ctx, r.user, "", "app.run.create", "app", a.ID, fmt.Sprintf("run %d: %s", run.ID, store.Cut(redact.Line(strings.Join(run.Command, " ")), 200)))
	if err := store.ForgetRuns(ctx, s.db, a.ID, config.RunsKept); err != nil {
		return nil, err
	}
	if run, err = store.FindRun(ctx, s.db, a.ID, run.ID); err != nil {
		return nil, err
	}
	if run == nil {
		return nil, fail(404, noRun)
	}
	jobs, _ = s.work.Jobs.Jobs(ctx, manifests.Name(a.ID)) // without them it is pending
	return &response{status: 201, value: runOut(run, reconciler.StateOf(run, jobs))}, nil
}

func (s *Server) listRuns(r *request) (*response, error) {
	id, err := r.id("app_id")
	if err != nil {
		return nil, err
	}
	a, err := s.jobsApp(r, id, false)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	runs, err := store.Runs(ctx, s.db, a.ID, config.RunsKept)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(runs))
	if len(runs) == 0 {
		return &response{status: 200, value: out}, nil
	}
	jobs, err := s.clusterJobs(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	states, err := s.work.Settle(ctx, runs, jobs)
	if err != nil {
		return nil, err
	}
	for i, run := range runs {
		out[i] = runOut(run, states[run.ID])
	}
	return &response{status: 200, value: out}, nil
}

func (s *Server) run(ctx context.Context, app, id int64) (*store.Run, error) {
	run, err := store.FindRun(ctx, s.db, app, id)
	if err == nil && run == nil {
		return nil, fail(404, noRun)
	}
	return run, err
}

func (s *Server) getRun(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	n, e2 := r.id("run_id")
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.jobsApp(r, id, false)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	run, err := s.run(ctx, a.ID, n)
	if err != nil {
		return nil, err
	}
	jobs, err := s.clusterJobs(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	states, err := s.work.Settle(ctx, []*store.Run{run}, jobs)
	return &response{status: 200, value: runOut(run, states[run.ID])}, err
}

func (s *Server) runLogs(r *request) (*response, error) {
	a, id, tail, err := s.logsOf(r, "run_id")
	if err != nil {
		return nil, err
	}
	run, err := s.run(r.Context(), a.ID, id)
	if err != nil {
		return nil, err
	}
	return s.logLines(r.Context(), a, manifests.RunJobName(run.ID), tail)
}

// --- sleep ---

// sleepApp takes an app's pods away. It keeps its data, its domains and its place in the project.
func (s *Server) sleepApp(r *request, a *store.App) (*response, error) {
	if a.Status == "suspended" {
		return nil, suspendedSo("it can't be put to sleep.")
	}
	ctx := r.Context()
	if err := s.limit.CheckSleep(ctx, a.ID); err != nil {
		return nil, err
	}
	ok, err := store.Sleep(ctx, s.db, a.ID)
	if err != nil {
		return nil, err
	}
	if ok {
		s.db.Audit(ctx, r.user, "", "app.sleep", "app", a.ID, "")
		if err := s.work.StopJobs(ctx, a); err != nil { // the reconciler does it again
			slog.Warn("stopping the jobs of an app that sleeps failed", "app", a.ID, "err", err)
		}
	}
	return s.changedApp(ctx, a.ID)
}

func (s *Server) wakeApp(r *request, a *store.App) (*response, error) {
	if a.Status == "suspended" {
		return nil, suspendedSo("it can't be woken. Contact an administrator.")
	}
	ctx := r.Context()
	if err := s.limit.CheckSleep(ctx, a.ID); err != nil {
		return nil, err
	}
	if !a.Sleeping {
		return s.changedApp(ctx, a.ID)
	}
	ctx = s.set.Hold(ctx)
	var locks store.Locks
	if a.ProjectID.Valid {
		locks.Projects = []int64{a.ProjectID.Int64}
	}
	ok := false
	err := s.db.Locked(ctx, locks, func(tx *store.Tx) error {
		if a.ProjectID.Valid {
			ps, err := store.Projects(ctx, tx, "WHERE p.id = ?", a.ProjectID.Int64)
			if err != nil {
				return err
			}
			if len(ps) == 0 {
				return fail(404, noApp)
			}
			limit, err := s.projectAppLimit(ctx, tx, ps[0])
			if err != nil {
				return err
			}
			n, err := store.Count(ctx, tx, liveApps, ps[0].ID)
			if err != nil {
				return err
			}
			if n > limit {
				return fail(409, fmt.Sprintf("This project is over its limit of %d app%s, so this app can't be woken. Delete an app, or ask an administrator to raise the limit.",
					limit, map[bool]string{true: "s"}[limit != 1]))
			}
		}
		var err error
		ok, err = store.Wake(ctx, tx, a.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if ok {
		s.db.Audit(ctx, r.user, "", "app.wake", "app", a.ID, "")
	}
	return s.changedApp(ctx, a.ID)
}
