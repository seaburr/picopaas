package kaisen

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/safely"
	"github.com/seaburr/picopaas/server/internal/store"
)

// A step of a run: the model answers, its tools run, and that goes on until it asks a question, finishes, reaches a limit or has
// had its turns. Port of the loop in app/kaisen/builder.py.
//
// People and the watchdog can take a run away from the worker at any time. So every write is a transaction of its own that first
// makes sure that the run is still this attempt's (hold), and what comes back too late is thrown away.

const (
	stepTime     = 15 * time.Minute
	runSteps     = 4 // of a run without anybody pressing Resume
	bigSteps     = 6 // with the foundation
	gateItems    = 5
	gateItem     = 80 // characters
	planRefusal  = "Show the plan first: write PLAN.md, then call ask_human with the plan and wait for the answer."
	planUnticked = "PLAN.md still has"
	cutOff       = "Your previous reply was cut off at the output limit and was lost."
	goOn         = "Continue: use the tools, or call finish when the project is complete."
	noKey        = "No Anthropic API key is set for this project. Add one in Kaisen settings."
	repeated     = "Repeat detector: identical call 3 times in a row; run stopped."
	notRun       = "Not run: this run has ended."
)

var unticked = regexp.MustCompile(`(?m)^[^\S\n]*[-*+][^\S\n]+\[ \][^\S\n]*(.*\S)?[^\S\n]*$`)

// errGone is a run that is no longer this step's: somebody stopped it, deleted its build, or the watchdog gave it to another
// attempt. Also a worker that isn't the leader any more. Nothing may be written then.
var errGone = errors.New("kaisen: the run is no longer this step's")

// halt ends a run and tells people why.
type halt struct{ status, kind, text, reason string }

func (h *halt) Error() string { return h.text }

func stopped(text string) error { return &halt{"stopped", "budget", text, ""} }
func crash(text string) error   { return &halt{"error", "error", text, ""} }

// stuck is a call that took too long. The run is tried again.
type stuck string

func (s stuck) Error() string { return string(s) }

type step struct {
	w          *Worker
	run, build int64
	project    int64
	attempt    int
	answers    bool // a run that only answers a question
	started    time.Time
	jar        jar
	fetches    int
	recent     []string // the calls of tools, to notice one that the model repeats
	done       bool     // the run is finished
}

// ours checks that the run is still this step's.
func (s *step) ours(ctx context.Context, q store.Q) error {
	var attempt int
	var status string
	var gone store.Time
	err := q.QueryRowContext(ctx, "SELECT r.attempt, r.status, b.deleted_at FROM kaisen_runs r JOIN kaisen_builds b ON b.id = r.build_id WHERE r.id = ?", s.run).Scan(&attempt, &status, &gone)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (attempt != s.attempt || status != "queued" && status != "running" || gone.Valid) {
		return errGone
	}
	return err
}

// hold runs fn in a transaction that has the run. The project's lock is the one that everybody takes who changes a run, and it
// comes first, so what fn reads is the latest (K174).
func (s *step) hold(ctx context.Context, fn func(tx *store.Tx) error) error {
	s.w.bump()
	return s.w.DB.LockProjects(ctx, []int64{s.project}, func(tx *store.Tx) error {
		if err := s.ours(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE kaisen_runs SET last_progress_at = ? WHERE id = ?", store.At(s.w.now()), s.run); err != nil {
			return err
		}
		return fn(tx)
	})
}

// alive tells the watchdog that something still happens.
func (s *step) alive(ctx context.Context) error {
	return s.hold(ctx, func(*store.Tx) error { return nil })
}

func (s *step) load(ctx context.Context, q store.Q) (*Run, *Build, error) {
	r, err := RunByID(ctx, q, s.run)
	if err != nil {
		return nil, nil, err
	}
	b, err := BuildByID(ctx, q, s.build)
	if err == nil && (r == nil || b == nil) {
		err = errGone
	}
	return r, b, err
}

// save stores what a step changes about its run; its build has the same status.
func (r *Run) save(ctx context.Context, tx *store.Tx, now time.Time) error {
	if r.Ended() {
		r.FinishedAt = store.At(now)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE kaisen_runs SET status = ?, messages = ?, pending = ?, summary = ?, suggestions = ?, review = ?, error = ?, error_reason = ?, finished_at = ? WHERE id = ?",
		r.Status, r.Messages, r.Pending, r.Summary, r.Suggestions, r.Review, r.Error, r.Reason, r.FinishedAt, r.ID); err != nil {
		return err
	}
	return mirror(ctx, tx, r.BuildID, r.Status)
}

// end ends a run and tells its people why.
func (r *Run) end(ctx context.Context, db *store.DB, tx *store.Tx, h *halt, now time.Time) error {
	r.Status, r.Error = h.status, sql.NullString{String: h.text, Valid: true}
	if h.reason != "" {
		r.Reason = sql.NullString{String: h.reason, Valid: true}
	}
	if err := r.save(ctx, tx, now); err != nil {
		return err
	}
	return Tell(ctx, db, tx, r.BuildID, sql.NullInt64{Int64: r.ID, Valid: true}, h.kind, h.text, "open")
}

// gone says why nobody may go on with a run: its project was suspended, or whoever started it can't work in it any more.
func gone(ctx context.Context, q store.Q, b *Build, starter int64) error {
	leave := func(text string) error { return &halt{"stopped", "error", text, "starter_gone"} }
	var project string
	if err := q.QueryRowContext(ctx, "SELECT status FROM projects WHERE id = ?", b.ProjectID).Scan(&project); err != nil {
		return err
	}
	if project == "suspended" {
		return &halt{"stopped", "error", "This project was suspended by an administrator.", "suspended"}
	}
	var status string
	err := q.QueryRowContext(ctx, "SELECT status FROM users WHERE id = ?", starter).Scan(&status)
	switch {
	case errors.Is(err, sql.ErrNoRows) || status == "deleted":
		return leave("The person who started this run no longer has an account.")
	case err != nil:
		return err
	case status == "rejected":
		return leave("The access request of the person who started this run was rejected.")
	case status == "pending":
		return leave("The person who started this run is not approved yet.")
	case status != "active":
		return leave("The person who started this run was suspended.")
	}
	n, err := store.Count(ctx, q, "SELECT COUNT(*) FROM project_members WHERE project_id = ? AND user_id = ?", b.ProjectID, starter)
	if err == nil && n == 0 {
		return leave("The person who started this run is no longer a member of this project.")
	}
	return err
}

func (r *Run) starter(b *Build) int64 {
	if r.StartedBy.Valid {
		return r.StartedBy.Int64
	}
	return b.CreatedBy
}

// limit says which spending limit a run has reached, or "".
func (r *Run) limit(ctx context.Context, q store.Q, set *Settings, now time.Time) (string, error) {
	today, err := SpentSince(ctx, q, set.Project.ID, Midnight(now))
	if err != nil {
		return "", err
	}
	total, err := SpentOn(ctx, q, r.BuildID, sql.NullInt64{})
	if err != nil {
		return "", err
	}
	switch {
	case r.Cost >= set.Caps.Run:
		return fmt.Sprintf("Run cap $%.2f reached.", set.Caps.Run), nil
	case today >= set.Caps.Day:
		return fmt.Sprintf("Daily cap $%.2f reached.", set.Caps.Day), nil
	case total >= set.Caps.Build:
		return fmt.Sprintf("Build cap $%.2f reached.", set.Caps.Build), nil
	}
	return OverLimit(ctx, q, set.Project.ID, r.BuildID, r.StartedBy.Int64, false, now)
}

// do runs the step. An error is the platform's own trouble: the run stays as it is, and the worker tries again.
func (s *step) do(ctx context.Context) error {
	err := safely.Do(func() error { return s.turns(ctx) })
	var bug *safely.Panicked
	if errors.As(err, &bug) { // it would happen again
		err = crash("Kaisen ran into a bug of its own. Resume to retry.")
	}
	var h *halt
	var late stuck
	switch {
	case errors.Is(err, errGone):
		return nil
	case errors.As(err, &h):
		err = s.hold(ctx, func(tx *store.Tx) error {
			r, _, err := s.load(ctx, tx)
			if err != nil {
				return err
			}
			return r.end(ctx, s.w.DB, tx, h, s.w.now())
		})
	case errors.As(err, &late):
		return s.w.hung(ctx, s.run, s.project, s.attempt, string(late))
	}
	if errors.Is(err, errGone) {
		return nil
	}
	return err
}

func (s *step) turns(ctx context.Context) error {
	if err := s.hold(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE kaisen_runs SET status = 'running', error = NULL, error_reason = NULL WHERE id = ?", s.run); err != nil {
			return err
		}
		return mirror(ctx, tx, s.build, "running")
	}); err != nil {
		return err
	}
	most, what := stepTurns, "Step turn"
	if s.answers {
		most, what = discussTurns, "Discuss turn"
	}
	for range most {
		if s.w.leaving() { // the worker shuts down; the next one goes on from here
			return errGone
		}
		more, err := s.turn(ctx)
		if err != nil || !more {
			return err
		}
	}
	return s.hold(ctx, func(tx *store.Tx) error {
		r, b, err := s.load(ctx, tx)
		if err != nil {
			return err
		}
		set, _, err := s.w.settings(ctx, tx, b)
		if err != nil {
			return err
		}
		if why, err := r.limit(ctx, tx, set, s.w.now()); err != nil {
			return err
		} else if why != "" {
			return stopped(why)
		}
		m, err := FileText(ctx, tx, b.ID, manifestPath)
		if err != nil {
			return err
		}
		steps := runSteps
		if ParseFoundation(m.String).On {
			steps = bigSteps
		}
		if _, known := prices[set.Model]; s.answers || r.Messages.Steps() >= steps || s.w.now().Sub(s.started) > stepTime || !known || set.Key == "" {
			return stopped(fmt.Sprintf("%s limit (%d) reached.", what, most))
		}
		next, err := afresh(ctx, tx, b, set.Project, r.Messages, "auto") // and the worker comes back to it
		if err != nil {
			return err
		}
		r.Messages = append(r.Messages, next)
		return r.save(ctx, tx, s.w.now())
	})
}

// plan is what a turn needs to know.
type plan struct {
	talk              *Talk
	key               string
	packages, reviews bool // what is still to come when the builder finishes
}

func (s *step) prepare(ctx context.Context) (*plan, error) {
	p := &plan{}
	ctx = s.w.Settings.Hold(ctx) // mayRead needs one inside the transaction
	err := s.hold(ctx, func(tx *store.Tx) error {
		r, b, err := s.load(ctx, tx)
		if err != nil {
			return err
		}
		if err := gone(ctx, tx, b, r.starter(b)); err != nil {
			return err
		}
		set, _, err := s.w.settings(ctx, tx, b)
		if err != nil {
			return err
		}
		if s.w.now().Sub(s.started) > stepTime {
			return &halt{"stopped", "limit", fmt.Sprintf("Step wall-clock limit (%d min) reached.", int(stepTime.Minutes())), ""}
		}
		if _, ok := prices[set.Model]; !ok {
			return crash("Unknown model '" + set.Model + "'; refusing to run.")
		}
		if set.Key == "" {
			return crash(noKey)
		}
		if why, err := r.limit(ctx, tx, set, s.w.now()); err != nil {
			return err
		} else if why != "" {
			return stopped(why)
		}
		if r.Messages.others(set.Model) { // somebody chose another model, which can't read what this one thought
			next, err := afresh(ctx, tx, b, set.Project, r.Messages, "model")
			if err != nil {
				return err
			}
			r.Messages = append(r.Messages, next)
			if err := r.save(ctx, tx, s.w.now()); err != nil {
				return err
			}
		}
		p.key = set.Key
		p.packages = !s.answers && set.Packages == "on" && !r.Messages.marked(packageMark)
		p.reviews = !s.answers && set.Reviewer == "on" && !r.Messages.marked(reviewMark)
		p.talk = &Talk{Role: Builder, Model: set.Model, Effort: set.Effort, Messages: r.Messages.View(), Domains: set.Domains, Guidance: GuidanceOf(set.Notes.Text.String, b.Notes.Text.String)}
		if s.answers {
			p.talk.Role = Discusser
		} else if p.talk.Web, err = s.w.mayRead(ctx, tx, b, set); err != nil {
			return err
		}
		p.talk.Engines, err = EnginesOf(ctx, tx)
		return err
	})
	return p, err
}

// others reports whether another model wrote the latest answer that the model would see.
func (m Messages) others(model string) bool {
	for _, x := range slices.Backward(m) {
		o, mark := isCheckpoint(x)
		if by := Text(get(o, "model")); get(o, "role") == "assistant" && by != "" {
			return by != model
		}
		if mark {
			return false
		}
	}
	return false
}

// mayRead reports whether a run may use the web. A build with secrets may not: a page could talk the model into code that sends
// them out (K16), and unless the administrators allow it, the same goes for a preview with data of its own (K190).
func (w *Worker) mayRead(ctx context.Context, q store.Q, b *Build, set *Settings) (bool, error) {
	if !set.WebOn() || !slices.Contains(webModels, set.Model) {
		return false, nil
	}
	p := &Preview{Build: b}
	var err error
	if p.Own, err = Secrets(ctx, q, b.ID); err != nil || len(p.Own) > 0 {
		return false, err
	}
	if !w.Settings.Bool(ctx, "kaisen_web_blocked_with_app_credentials") {
		return true, nil
	}
	if p.App, err = b.App(ctx, q); err != nil {
		return false, err
	}
	if a := p.App; a != nil {
		env, err := store.Env(ctx, q, a.ID)
		if err != nil {
			return false, err
		}
		for _, e := range env {
			p.Env = append(p.Env, *e)
		}
		if a.WantDB || a.WantStorage || a.VolumeGi.Valid || p.handmade() {
			return false, nil
		}
	}
	text, err := FileText(ctx, q, b.ID, manifestPath)
	m, _ := manifest(text.String)
	return !slices.ContainsFunc([]string{"database", "bucket", "volume"}, func(k string) bool { v := get(m, k); return !off(v) && v != "" }), err
}

// ask sends a request. A model that doesn't answer in time makes the step stuck.
func (s *step) ask(ctx context.Context, key string, t *Talk, what string) (*Reply, error) {
	if !s.w.leads(ctx) {
		return nil, errGone
	}
	call, stop := context.WithTimeout(ctx, s.w.Config.Patience.Model)
	defer stop()
	reply, err := s.w.Model.Ask(call, key, t)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, ErrSilent):
		return nil, stuck(what + " call timed out")
	case err == nil && !s.w.leads(ctx):
		return nil, errGone
	}
	return reply, err
}

// bill records what an answer cost, and that the model has read the web: its build then keeps no password that a page could ask
// for (K206). Without a record there is no run.
func (s *step) bill(ctx context.Context, model string, reply *Reply) error {
	err := s.hold(ctx, func(tx *store.Tx) error {
		usd := Cost(model, reply.Usage)
		u := reply.Usage
		if _, err := s.w.DB.Insert(ctx, tx, "INSERT INTO kaisen_events (run_id, build_id, project_id, user_id, model, kind, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, web_searches, usd, `at`) "+
			"SELECT id, build_id, ?, started_by, ?, NULL, ?, ?, ?, ?, ?, ?, ? FROM kaisen_runs WHERE id = ?",
			s.project, model, u.In, u.Out, u.CacheWrite, u.CacheRead, u.Searches, usd, store.At(s.w.now()), s.run); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE kaisen_runs SET cost_usd = cost_usd + ? WHERE id = ?", usd, s.run); err != nil {
			return err
		}
		if !reply.read() {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE kaisen_builds SET used_web = TRUE WHERE id = ?", s.build); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM kaisen_secrets WHERE build_id = ? AND name = ?", s.build, TestSecret)
		return err
	})
	if err != nil && !errors.Is(err, errGone) && ctx.Err() == nil {
		slog.Error("a model call could not be recorded", "run", s.run, "error", err)
		return crash("Metering failed; run stopped.")
	}
	return err
}

// read reports whether the model used the web for its answer.
func (r *Reply) read() bool {
	return slices.ContainsFunc(Blocks(pyjson.Obj{{K: "content", V: r.Content}}), func(b pyjson.Obj) bool {
		switch get(b, "type") {
		case "web_search_tool_result", "web_fetch_tool_result":
			return true
		case "server_tool_use":
			return get(b, "name") == "web_search" || get(b, "name") == "web_fetch"
		}
		return false
	})
}

// turn is one answer of the model and what its tools do. It reports whether another turn follows.
func (s *step) turn(ctx context.Context) (more bool, err error) {
	p, err := s.prepare(ctx)
	if err != nil {
		return false, err
	}
	reply, err := s.ask(ctx, p.key, p.talk, "Model")
	var no ModelError
	var late stuck
	switch {
	case errors.As(err, &no):
		return false, crash(string(no))
	case err != nil && !errors.As(err, &late) && !errors.Is(err, errGone) && ctx.Err() == nil:
		slog.Error("the model client failed", "run", s.run, "error", err)
		return false, crash("Unexpected model client failure")
	case err != nil:
		return false, err
	}
	if err := s.bill(ctx, p.talk.Model, reply); err != nil {
		return false, err
	}
	r, b, err := s.load(ctx, s.w.DB)
	if err != nil {
		return false, err
	}
	if err := gone(ctx, s.w.DB, b, r.starter(b)); err != nil { // while the model wrote: none of its calls may run
		return false, err
	}
	switch reply.Stop {
	case "refusal":
		return false, &halt{"stopped", "refusal", "The model refused this request.", ""}
	case "schema_enforcement_failed":
		return false, crash("The model could not produce a valid tool call (schema enforcement failed). " +
			"Nothing from that reply was saved; press Resume to retry.")
	case "max_tokens": // the calls in it are cut off too, so the whole answer goes. Once, the model hears how to avoid that.
		if r.Messages.marked(cutOff) {
			return false, crash("Model hit max_tokens twice; step stopped. Resume to retry.")
		}
		return true, s.write(ctx, func(r *Run) error {
			r.Messages = r.Messages.withNote(cutOff + " Nothing from it was saved. Write at most one or two files per reply. " +
				"For a long file, write a first part with write_file, then add the rest with edit_file in later replies.")
			return nil
		})
	}
	t := &turn{step: s, run: r, build: b, said: append(slices.Clone(r.Messages), pyjson.Obj{{K: "role", V: "assistant"}, {K: "content", V: reply.Content}, {K: "model", V: p.talk.Model}})}
	if reply.Stop == "pause_turn" { // a search of the provider's isn't over; sending this back goes on with it
		return true, s.write(ctx, func(r *Run) error { r.Messages = t.said; return nil })
	}
	calls := slices.DeleteFunc(Blocks(pyjson.Obj{{K: "content", V: reply.Content}}), func(b pyjson.Obj) bool { return get(b, "type") != "tool_use" })
	if len(calls) == 0 {
		return true, s.write(ctx, func(r *Run) error { r.Messages = append(t.said, user(goOn)); return nil })
	}
	if s.repeats(calls) {
		for _, c := range calls {
			t.result(c, repeated, true)
		}
		if err := t.close(ctx, nil); err != nil {
			return false, err
		}
		return false, stopped("Repeat detector: the same call was made 3 times in a row.")
	}
	return t.play(ctx, calls, p)
}

// write changes the run.
func (s *step) write(ctx context.Context, change func(*Run) error) error {
	return s.hold(ctx, func(tx *store.Tx) error {
		r, err := RunByID(ctx, tx, s.run)
		if err != nil {
			return err
		}
		if err := change(r); err != nil {
			return err
		}
		return r.save(ctx, tx, s.w.now())
	})
}

func (s *step) repeats(calls []pyjson.Obj) bool {
	for _, c := range calls {
		in, _ := pyjson.Marshal(get(c, "input"), pyjson.Sorted)
		s.recent = append(s.recent, show(get(c, "name"))+" "+string(in))
	}
	n := len(s.recent)
	return n >= 3 && s.recent[n-1] == s.recent[n-2] && s.recent[n-2] == s.recent[n-3]
}

// turn is the model's answer while its tools run.
type turn struct {
	*step
	run      *Run // as it was before
	build    *Build
	said     Messages // with the answer
	results  []any
	question pyjson.Obj // the call that asks people something
	asks     string
	summary  *string // the builder has finished
	response []string
	packages []string
}

func (t *turn) result(call pyjson.Obj, text string, failed bool) {
	r := pyjson.Obj{{K: "type", V: "tool_result"}, {K: "tool_use_id", V: get(call, "id")}, {K: "content", V: text}}
	if failed {
		r = append(r, pyjson.KV{K: "is_error", V: true})
	}
	t.results = append(t.results, r)
}

// now is the history with the results so far.
func (t *turn) now() Messages {
	return append(slices.Clone(t.said), pyjson.Obj{{K: "role", V: "user"}, {K: "content", V: slices.Clone(t.results)}})
}

// close stores the history, and whatever else change does. Every call has to have a result by then, or the history is no good.
func (t *turn) close(ctx context.Context, change func(*Run) error) error {
	return t.write(ctx, func(r *Run) error {
		r.Messages = t.now()
		if change != nil {
			return change(r)
		}
		return nil
	})
}

func (t *turn) play(ctx context.Context, calls []pyjson.Obj, p *plan) (more bool, err error) {
	for i, c := range calls {
		text, ok, err := t.call(ctx, c)
		var no ToolError
		var h *halt
		switch {
		case errors.As(err, &no):
			t.result(c, "Error: "+string(no), true)
		case errors.As(err, &h): // a deployment found out that nobody may go on
			for _, c := range calls[i:] {
				t.result(c, notRun, true)
			}
			return false, errors.Join(t.close(ctx, nil), err)
		case err != nil:
			return false, err
		case get(c, "name") == "ask_human": // the answer will be its result
		default:
			t.result(c, text, !ok)
		}
	}
	switch {
	case t.summary != nil:
		if t.question != nil {
			t.result(t.question, "Not asked: you called finish in the same reply.", true)
		}
		return t.finish(ctx, p)
	case t.question != nil:
		return false, t.hold(ctx, func(tx *store.Tx) error {
			r, err := RunByID(ctx, tx, t.step.run)
			if err != nil {
				return err
			}
			results := t.results
			if results == nil {
				results = []any{}
			}
			r.Messages, r.Status = t.said, "waiting"
			r.Pending.V = pyjson.Obj{{K: "results", V: results}, {K: "ask_id", V: get(t.question, "id")}}
			if err := r.save(ctx, tx, t.w.now()); err != nil {
				return err
			}
			return Tell(ctx, t.w.DB, tx, r.BuildID, sql.NullInt64{Int64: r.ID, Valid: true}, "question", t.asks, "open")
		})
	}
	return true, t.close(ctx, nil)
}

// call runs one tool. ok is false for a result that says that something is wrong.
func (t *turn) call(ctx context.Context, c pyjson.Obj) (text string, ok bool, err error) {
	name := Text(get(c, "name"))
	in, _ := get(c, "input").(pyjson.Obj)
	if t.answers && !Discusser.may(name) { // whatever it was offered
		return "", false, ToolError("This is a discuss run: you can only read files and answer. Change requests are made as a build request, not here.")
	}
	if (writes(name) || name == "deploy_preview" || name == "finish") && !(writes(name) && isPlan(in)) && PlanPending(t.build, t.run) {
		return "", false, ToolError(planRefusal)
	}
	within, stop := context.WithTimeout(ctx, t.w.Config.Patience.Tool)
	defer stop()
	switch name {
	case "ask_human":
		q, err := need(in, "question")
		if err == nil && t.question != nil {
			err = ToolError("Only one question at a time.")
		}
		if err == nil {
			t.question, t.asks = c, q
		}
		return "", true, err
	case "finish":
		return t.ends(ctx, in)
	case "deploy_preview":
		text, ok, err = t.deploy(within)
	case "http_request":
		if t.fetches++; t.fetches > maxRequests {
			return "", false, tooMany(maxRequests)
		}
		if err = t.alive(within); err == nil {
			text, err = t.fetch(within, in, false)
		}
		ok = true
	default:
		ok = true
		err = t.hold(within, func(tx *store.Tx) error {
			hide := NewMask()
			if name == "read_reference" {
				if _, hide, err = t.w.settings(within, tx, t.build); err != nil {
					return err
				}
			}
			text, err = (&Workspace{Config: t.w.Config, DB: t.w.DB, Tx: tx, Build: t.step.build, Hide: hide}).Use(within, name, in)
			return err
		})
	}
	if within.Err() != nil && ctx.Err() == nil {
		return "", false, stuck("A tool call timed out")
	}
	return text, ok, err
}

func isPlan(in pyjson.Obj) bool {
	p, err := CleanPath(Text(get(in, "path")))
	return err == nil && p == planFile
}

// planGate refuses to finish while the plan has open items; once in a run, so the second time goes through.
func planGate(text string, m Messages) string {
	all := unticked.FindAllStringSubmatch(text, -1)
	if len(all) == 0 || m.refused(planUnticked) {
		return ""
	}
	var shown []string
	for _, x := range all[:min(len(all), gateItems)] {
		item := cmp.Or(clean(x[1]), "(empty item)")
		if len([]rune(item)) > gateItem {
			item = clip(item, gateItem-3, "...")
		}
		shown = append(shown, item)
	}
	return fmt.Sprintf("%s %d unticked items: %s. Tick the ones you finished, remove or explain the rest "+
		"(in PLAN.md and your summary), then call finish again.", planUnticked, len(all), strings.Join(shown, "; "))
}

// ends handles a call of finish: it's refused while there is something to do first.
func (t *turn) ends(ctx context.Context, in pyjson.Obj) (string, bool, error) {
	summary, err := need(in, "summary")
	if err != nil {
		return "", false, err
	}
	if !t.answers {
		plan, err := FileText(ctx, t.w.DB, t.step.build, planFile)
		if err != nil {
			return "", false, err
		}
		t.response, t.packages = responses(in, maxResponses, "review_response"), responses(in, maxPackageAnswers, "package_response", "review_response")
		now := t.now()
		for _, no := range []string{planGate(plan.String, t.run.Messages), t.run.reviewGate(t.response, now), t.run.packageGate(t.packages, now)} {
			if no != "" {
				return no, false, nil
			}
		}
	}
	t.summary = &summary
	return "ok", true, nil
}

// finish stores the summary, and has the work checked if the project wants that.
func (t *turn) finish(ctx context.Context, p *plan) (more bool, err error) {
	now := t.now()
	checks := p.packages || p.reviews
	if err := t.close(ctx, func(r *Run) error {
		if !t.answers {
			review := r.reviewed()
			if r.inReviewRound() {
				review = with(with(review, "response", anys(t.response)), "files_changed", now.changed(reviewMark, anyFile))
			}
			if r.inPackageRound() {
				review = with(review, "packages", with(with(r.packages(), "response", anys(t.packages)), "files_changed", now.changed(packageMark, ofPackages)))
			}
			if review != nil {
				r.Review.V = review
			}
		}
		text, next := suggestions(*t.summary)
		r.Summary, r.Suggestions.V = sql.NullString{String: text, Valid: true}, next
		if !checks {
			r.Status = "done"
		}
		return nil
	}); err != nil || !checks {
		t.step.done = err == nil
		return false, err
	}
	if p.packages {
		found, err := t.step.packages(ctx)
		if err != nil {
			return false, err
		}
		if found != nil {
			if err := t.write(ctx, func(r *Run) error {
				r.Review.V = with(r.reviewed(), "packages", found)
				switch get(found, "verdict") {
				case "outdated":
					more = true
					r.Messages = r.Messages.withNote(packageNote(texts(get(found, "findings"))))
				case "current":
					r.Messages = r.Messages.withNote(packageMark + " current")
				default:
					r.Messages = r.Messages.withNote(packageMark + " " + show(get(found, "note")))
				}
				return nil
			}); err != nil || more {
				return more, err
			}
		}
	}
	var said pyjson.Obj
	if p.reviews {
		if said, err = t.review(ctx); err != nil {
			return false, err
		}
	}
	err = t.write(ctx, func(r *Run) error {
		if said != nil {
			if p := r.packages(); p != nil {
				r.Review.V = append(said, pyjson.KV{K: "packages", V: p})
			} else {
				r.Review.V = said
			}
			switch get(said, "verdict") {
			case "changes":
				more = true
				r.Messages = r.Messages.withNote(reviewNote(texts(get(said, "findings"))))
				return nil
			case "approve":
				r.Messages = r.Messages.withNote(reviewMark + " approve")
			default:
				r.Messages = r.Messages.withNote(reviewMark + " " + show(get(said, "note")))
			}
		}
		r.Status = "done"
		return nil
	})
	t.step.done = err == nil && !more
	return more, err
}

// ---- a second model that looks at the work

type consultation struct {
	role   Role
	model  string
	turns  int
	submit string // the tool with its verdict
	remind string
	who    string // in the reason for a skip
	what   string
}

// consult lets another model look at the work until it submits a verdict. why is set when there won't be one: the work then counts
// as unchecked, which is no reason to fail the run.
func (s *step) consult(ctx context.Context, c consultation, seed string, tool func(ctx context.Context, name string, in pyjson.Obj) (string, error)) (verdict pyjson.Obj, why string, err error) {
	if _, ok := prices[c.model]; !ok {
		return nil, "unknown " + c.what + " " + c.model, nil
	}
	messages := []any{user(seed)}
	for range c.turns {
		var key string
		if err := s.hold(ctx, func(tx *store.Tx) error {
			r, b, err := s.load(ctx, tx)
			if err != nil {
				return err
			}
			if err := gone(ctx, tx, b, r.starter(b)); err != nil {
				return err
			}
			set, _, err := s.w.settings(ctx, tx, b)
			if err != nil {
				return err
			}
			key = set.Key
			why, err = r.limit(ctx, tx, set, s.w.now())
			return err
		}); err != nil || why != "" {
			return nil, why, err
		}
		timedOut := map[Role]string{Reviewer: "Review model", Steward: "Package check model"}[c.role]
		reply, err := s.ask(ctx, key, &Talk{Role: c.role, Model: c.model, Effort: checkEffort, Messages: messages}, timedOut)
		var no ModelError
		var late stuck
		switch {
		case errors.As(err, &no):
			return nil, string(no), nil
		case err != nil && !errors.As(err, &late) && !errors.Is(err, errGone) && ctx.Err() == nil:
			slog.Error("the model client failed", "run", s.run, "error", err)
			return nil, "unexpected model client failure", nil
		case err != nil:
			return nil, "", err
		}
		var h *halt
		if err := s.bill(ctx, c.model, reply); errors.As(err, &h) {
			return nil, "metering failed", nil
		} else if err != nil {
			return nil, "", err
		}
		if slices.Contains([]string{"refusal", "max_tokens", "schema_enforcement_failed"}, reply.Stop) {
			return nil, c.who + " stopped (" + reply.Stop + ")", nil
		}
		messages = append(messages, pyjson.Obj{{K: "role", V: "assistant"}, {K: "content", V: reply.Content}})
		calls := slices.DeleteFunc(Blocks(pyjson.Obj{{K: "content", V: reply.Content}}), func(b pyjson.Obj) bool { return get(b, "type") != "tool_use" })
		if len(calls) == 0 {
			messages = append(messages, user(c.remind))
			continue
		}
		if i := slices.IndexFunc(calls, func(b pyjson.Obj) bool { return get(b, "name") == c.submit }); i >= 0 {
			in, _ := get(calls[i], "input").(pyjson.Obj)
			return in, "", nil
		}
		t := &turn{step: s}
		for _, call := range calls {
			in, _ := get(call, "input").(pyjson.Obj)
			within, stop := context.WithTimeout(ctx, s.w.Config.Patience.Tool)
			text, err := tool(within, Text(get(call, "name")), in)
			late := within.Err() != nil && ctx.Err() == nil
			stop()
			if late {
				return nil, "", stuck("A tool call timed out")
			}
			var no ToolError
			if errors.As(err, &no) {
				t.result(call, "Error: "+string(no), true)
			} else if err != nil {
				return nil, "", err
			} else {
				t.result(call, text, false)
			}
		}
		messages = append(messages, pyjson.Obj{{K: "role", V: "user"}, {K: "content", V: t.results}})
	}
	return nil, fmt.Sprintf("no verdict after %d turns", c.turns), nil
}

// ---- deployments

// deploy is the builder's deploy_preview: it brings the app up to date, waits for it and says how it does.
func (s *step) deploy(ctx context.Context) (text string, ok bool, err error) {
	db := s.w.DB
	var b *Build
	var hide *Mask
	if err := s.hold(ctx, func(tx *store.Tx) error {
		var r *Run
		if r, b, err = s.load(ctx, tx); err != nil {
			return err
		}
		if err := gone(ctx, tx, b, r.starter(b)); err != nil {
			return err
		}
		_, hide, err = s.w.settings(ctx, tx, b)
		return err
	}); err != nil {
		return "", false, err
	}
	if !s.w.leads(ctx) {
		return "", false, errGone
	}
	app, _, err := s.w.Deploy(ctx, b)
	var no *DeployError
	if errors.As(err, &no) {
		why := hide.Hide(no.Text)
		if err := s.hold(ctx, func(tx *store.Tx) error {
			return Tell(ctx, db, tx, b.ID, sql.NullInt64{Int64: s.run, Valid: true}, "deploy", "Preview not deployed: "+why, "open")
		}); err != nil {
			return "", false, err
		}
		if no.Final {
			why += " Code changes cannot fix this; call finish and tell the human."
		}
		return "", false, ToolError(why)
	}
	if err != nil {
		return "", false, err
	}
	if err := s.alive(ctx); err != nil {
		return "", false, err
	}
	m, seen, err := s.w.observe(ctx, b, app, hide)
	if err != nil {
		return "", false, err
	}
	laid := b.Laid
	if err := s.keepTests(ctx, &b, seen.logs); err != nil {
		return "", false, err
	}
	for until := s.w.now().Add(testsWait); seen.ok && b.Awaited(s.w.now()) && s.w.now().Before(until); {
		if err := s.w.sleep(ctx, pollEvery); err != nil { // what the reconciler has seen last may be from before the tests
			return "", false, err
		}
		log, err := s.w.Previews.Logs(ctx, app)
		if err != nil {
			return "", false, err
		}
		if err := s.keepTests(ctx, &b, hide.tidy(log)); err != nil {
			return "", false, err
		}
	}
	first := hide.Hide(b.testsSection(m))
	if len(laid) > 0 {
		first = "NOTE: " + strings.Join(laid, " ") + "\n" + first
	}
	if seen.ok {
		p, err := store.LiveProject(ctx, db, b.ProjectID)
		if err != nil {
			return "", false, err
		}
		token, err := s.w.token(ctx, app)
		if err != nil {
			return "", false, err
		}
		first += s.w.browserErrors(ctx, b.BrowserErrors && p != nil && p.BrowserErrors, m, seen.host, token, hide.plain)
	}
	return fit(first, seen.text), seen.ok, s.alive(ctx)
}

// keepTests stores the test results in a log, and reads the build again.
func (s *step) keepTests(ctx context.Context, b **Build, log string) error {
	return s.hold(ctx, func(tx *store.Tx) (err error) {
		if *b, err = BuildByID(ctx, tx, s.build); err != nil {
			return err
		}
		return (*b).RecordTests(ctx, tx, log, s.w.now())
	})
}

// observe waits for the version that was just deployed.
func (w *Worker) observe(ctx context.Context, b *Build, app int64, hide *Mask) (pyjson.Obj, *looked, error) {
	text, err := FileText(ctx, w.DB, b.ID, manifestPath)
	if err != nil {
		return nil, nil, err
	}
	m, _ := manifest(text.String)
	sum, err := bundleSum(ctx, w.DB, b.ID)
	if err != nil {
		return nil, nil, err
	}
	seen, err := w.look(ctx, app, hide, healthPath(m), sum)
	return m, seen, err
}
