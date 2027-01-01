package httpapi

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Kaisen: a project's settings, and its builds. Port of app/routers/kaisen.py. No request calls the model: it queues a run, and
// the worker does the rest.

const (
	noPage      = "That page doesn't exist."
	noBuild     = "We can't find that build."
	noBuildRun  = "We can't find that run."
	noPoint     = "We can't find that restore point."
	badPoint    = "That restore point can't be read."
	noModelKey  = "This project has no Anthropic API key yet. A project owner can add one in Kaisen settings."
	notStarted  = "This project has no Anthropic API key yet, so the build was created but not started. A project owner can add one in Kaisen settings, then press Build."
	emptyField  = "This can't be empty."
	noInterrupt = "That run has no step in progress to interrupt."
)

// refused turns a broken rule into an answer with this status. Other errors stay what they are.
func refused(err error, status int) error {
	var no kaisen.Refusal
	if errors.As(err, &no) {
		return fail(status, string(no))
	}
	return err
}

// noCredentials refuses text for the model that holds somebody's token or private key, before anything is stored. The audit log
// gets its kind, never the value.
func (s *Server) noCredentials(r *request, field, text string, build int64) error {
	hit := kaisen.ScanToken(text)
	if hit == nil {
		return nil
	}
	var kind, id any
	if build != 0 {
		kind, id = "kaisen_build", build
	}
	s.db.Audit(r.Context(), r.user, "", "kaisen.credential_blocked", kind, id, "field="+field+" kind="+hit.Kind)
	return fail(422, hit.InChat())
}

// readableBuild finds a build of one of the caller's projects, suspended ones too.
func (s *Server) readableBuild(r *request, id int64) (b ownBuild, err error) {
	if b.Build, err = kaisen.BuildByID(r.Context(), s.db, id); err != nil {
		return b, err
	}
	if b.Build == nil || b.DeletedAt.Valid {
		return b, fail(404, noBuild)
	}
	if b.in, err = store.MembershipOf(r.Context(), s.db, b.ProjectID, r.user.ID); err == nil && b.in == nil {
		return b, fail(404, noBuild)
	}
	return b, err
}

// build is readableBuild for a request that may change the build. A suspended project's builds can only be read.
func (s *Server) build(r *request, id int64) (ownBuild, error) {
	b, err := s.readableBuild(r, id)
	if err != nil {
		return b, err
	}
	if err := r.writable(&b.in.Project, b.in.Role == "owner"); err != nil {
		return b, err
	}
	return b, r.inKaisen(b)
}

// inKaisen refuses a write to a build that has moved out of Kaisen, but for the routes that movedToo marks.
func (r *request) inKaisen(b ownBuild) error {
	if b.Status == kaisen.Moved && !r.movedToo && !safeMethod(r.Method) {
		return fail(409, kaisen.ReadOnly)
	}
	return nil
}

func movedToo(fn func(*Server, *request) (*response, error)) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		r.movedToo = true
		return fn(s, r)
	}
}

// ownBuild is the build of a request, and the caller's place in its project.
type ownBuild struct {
	*kaisen.Build
	in *store.Membership
}

// onBuild wraps a handler of a path below /kaisen/builds/{build_id}.
func onBuild(fn func(*Server, *request, ownBuild) (*response, error)) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		b, _, err := s.buildPath(r, "")
		if err != nil {
			return nil, err
		}
		return fn(s, r, b)
	}
}

// buildPath reads the build's id and perhaps a second one from the path, reports them together with what is wrong with the body,
// and finds the build.
func (s *Server) buildPath(r *request, second string, bodies ...error) (ownBuild, int64, error) {
	id, e1 := r.id("build_id")
	var other int64
	var e2 error
	if second != "" {
		other, e2 = r.id(second)
	}
	if err := pyval.Join(append([]error{e1, e2}, bodies...)...); err != nil {
		return ownBuild{}, 0, err
	}
	b, err := s.build(r, id)
	return b, other, err
}

// lockBuild runs fn while nobody else can start, stop or change anything in the build's project.
func (s *Server) lockBuild(ctx context.Context, b ownBuild, fn func(*store.Tx) error) error {
	return s.db.LockProjects(ctx, []int64{b.ProjectID}, func(tx *store.Tx) error {
		now, err := kaisen.BuildByID(ctx, tx, b.ID)
		if err != nil {
			return err
		}
		if now == nil || now.DeletedAt.Valid {
			return fail(404, noBuild)
		}
		*b.Build = *now
		return fn(tx)
	})
}

func (s *Server) onBuildAudit(r *request, action string, b ownBuild, detail string) {
	s.db.Audit(r.Context(), r.user, "", action, "kaisen_build", b.ID, detail)
}

// sentFields names the fields of a body that hold something. The values never get into the audit log.
func sentFields(body any) string {
	o, _ := body.(pyjson.Obj)
	names := []string{}
	for _, kv := range o {
		if kv.V != nil {
			names = append(names, kv.K)
		}
	}
	slices.Sort(names)
	return "fields=" + strings.Join(names, ",")
}

// strip reads a text and takes the space around it away; one that has nothing else is refused.
func strip(m *pyval.Model, field, empty string, o pyval.Str) (string, bool) {
	v, ok := m.Str(field, o)
	if v = pyval.Strip(v); ok && v == "" {
		m.Refuse(field, empty)
		return "", false
	}
	return v, ok
}

// maybe is a pointer to a value that was sent, or nil.
func maybe[T any](v T, ok bool) *T {
	if !ok {
		return nil
	}
	return &v
}

func optional(m *pyval.Model, field string, most int) *string {
	return maybe(m.Str(field, pyval.Str{Nullable: true, Max: most}))
}

// sentText is optional for a field where null means the empty text, and not that nothing was sent.
func sentText(m *pyval.Model, field string, most int) *string {
	v, _ := m.Str(field, pyval.Str{Nullable: true, Max: most})
	return maybe(v, m.Has(field))
}

// --- settings and spending ---

func (s *Server) kaisenSettings(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	m, err := s.project(r, id, access{})
	if err != nil {
		return nil, err
	}
	return s.settingsNow(r, &m.Project, m.Role == "owner")
}

func (s *Server) settingsNow(r *request, p *store.Project, canEdit bool) (*response, error) {
	ctx := r.Context()
	set, err := s.kaisenSettingsOf(ctx, s.db, p)
	if err != nil {
		return nil, err
	}
	editor, err := s.emailOf(ctx, set.Notes.By)
	return &response{status: 200, value: set.View(editor, canEdit, s.set.Bool(ctx, "kaisen_uploads_enabled"))}, err
}

func readSettings(r *request) (c kaisen.SettingsChange, err error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return c, err
	}
	c.Key = optional(m, "anthropic_key", 500)
	c.ClearKey, _ = m.Bool("clear_anthropic_key", false, false)
	c.Model = sentText(m, "model", 64)
	c.Effort = sentText(m, "effort", 16)
	for i, name := range []string{"cap_run", "cap_day", "cap_build"} {
		v, valid, sent := m.Float(name)
		if !valid {
			v = math.NaN() // null is no amount
		}
		c.Caps[i] = maybe(v, sent)
	}
	c.Token = optional(m, "github_token", 500)
	c.ClearToken, _ = m.Bool("clear_github_token", false, false)
	c.Web = maybe(m.Bool("web_access", false, true))
	c.Reviewer = optional(m, "reviewer", 8)
	c.ReviewerModel = optional(m, "reviewer_model", 64)
	c.Packages = optional(m, "package_steward", 8)
	c.PlanFirst = maybe(m.Bool("plan_first", false, true))
	c.Instructions = optional(m, "instructions", 2*kaisen.MaxInstructions)
	if list, ok := m.Strings("web_allowed_domains", 20); ok {
		c.Domains = list
	}
	return c, m.Done()
}

func (s *Server) putKaisenSettings(r *request) (*response, error) {
	id, bad := r.id("project_id")
	c, err := readSettings(r)
	if err := pyval.Join(bad, err); err != nil {
		return nil, err
	}
	m, err := s.project(r, id, access{owner: true})
	if err != nil {
		return nil, err
	}
	if c.Instructions != nil {
		if err := s.noCredentials(r, "instructions", *c.Instructions, 0); err != nil {
			return nil, err
		}
	}
	ctx := r.Context()
	var before, after *kaisen.Settings
	if err := s.db.LockProjects(ctx, []int64{id}, func(tx *store.Tx) (err error) {
		if before, err = s.kaisenSettingsOf(ctx, tx, &m.Project); err != nil {
			return err
		}
		now := *before
		after = &now
		if err := after.Set(c); err != nil {
			return err
		}
		return after.Save(ctx, tx, s.secrets, r.user.ID)
	}); err != nil {
		if errors.Is(err, kaisen.ErrNoWeb) {
			return nil, fail(403, err.Error())
		}
		return nil, refused(err, 422)
	}
	audit := func(action, detail string) { s.db.Audit(ctx, r.user, "", action, "project", id, detail) }
	audit("kaisen.settings_update", sentFields(r.body))
	if text := after.Notes.Text.String; text != before.Notes.Text.String {
		audit("kaisen.instructions.update", fmt.Sprintf("scope=project length=%d", len([]rune(text))))
	}
	if before.WebOn() != after.WebOn() || !slices.Equal(before.Domains, after.Domains) {
		state := "off"
		if after.WebOn() {
			state = "on"
		}
		audit("kaisen.web_access_update", fmt.Sprintf("web_access=%s domains=%d", state, len(after.Domains)))
	}
	return s.settingsNow(r, &m.Project, true)
}

func (s *Server) kaisenMembers(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	m, err := s.project(r, id, access{})
	if err != nil {
		return nil, err
	}
	owner, only := m.Role == "owner", r.user.ID
	if owner {
		only = 0
	}
	all, err := kaisen.Members(r.Context(), s.db, id, only, time.Now())
	return &response{status: 200, value: pyjson.Obj{{K: "project_id", V: id}, {K: "can_edit", V: owner}, {K: "members", V: all}}}, err
}

func (s *Server) putKaisenMember(r *request) (*response, error) {
	id, e1 := r.id("project_id")
	user, e2 := r.id("user_id")
	m, bad := pyval.Body(r.body, r.sent)
	var limits [2]kaisen.LimitChange
	names := []string{"cap_day", "cap_build"}
	if bad == nil {
		for i, name := range names {
			v, valid, ok := m.Float(name)
			limits[i] = kaisen.LimitChange{Sent: ok, To: sql.NullFloat64{Float64: v, Valid: valid}}
		}
		bad = m.Done()
	}
	if err := pyval.Join(e1, e2, bad); err != nil {
		return nil, err
	}
	if _, err := s.project(r, id, access{owner: true}); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if err := s.db.LockProjects(ctx, []int64{id}, func(tx *store.Tx) error {
		if them, err := store.MembershipOf(ctx, tx, id, user); err != nil {
			return err
		} else if them == nil {
			return fail(404, "We can't find that member in this project.")
		}
		return kaisen.SetLimits(ctx, tx, id, user, r.user.ID, limits[0], limits[1])
	}); err != nil {
		return nil, refused(err, 422)
	}
	detail := fmt.Sprintf("member=%d ", user)
	for _, i := range []int{1, 0} { // by name
		if !limits[i].Sent {
			continue
		}
		to := "none"
		if limits[i].To.Valid {
			text, err := pyjson.Marshal(limits[i].To.Float64, pyjson.Response)
			if err != nil {
				return nil, err
			}
			to = string(text)
		}
		if !strings.HasSuffix(detail, " ") {
			detail += " "
		}
		detail += names[i] + "=" + to
	}
	s.db.Audit(ctx, r.user, "", "kaisen.member_limits_update", "project", id, detail)
	all, err := kaisen.Members(ctx, s.db, id, user, time.Now())
	if err != nil {
		return nil, err
	}
	if len(all) == 0 { // left a moment ago
		return nil, fail(404, "We can't find that member in this project.")
	}
	return &response{status: 200, value: all[0]}, nil
}

func (s *Server) projectSpend(r *request) (*response, error) {
	id, err := r.id("project_id")
	m := pyval.Query(r.URL.RawQuery)
	window, ok := m.Str("window", pyval.Str{})
	if err := pyval.Join(err, m.Done()); err != nil {
		return nil, err
	}
	if !ok {
		window = "7d"
	}
	if _, known := kaisen.Windows.Get(window); !known {
		return nil, fail(422, "window must be one of: 1d, 7d, 30d.")
	}
	p, err := s.project(r, id, access{})
	if err != nil {
		return nil, err
	}
	out, err := kaisen.SpendView(r.Context(), s.db, id, r.user.ID, p.Role == "owner", window, time.Now())
	return &response{status: 200, value: out}, err
}

func (s *Server) kaisenSpend(r *request) (*response, error) {
	m := pyval.Query(r.URL.RawQuery)
	id, _ := m.ID("project_id", true, false)
	if err := m.Done(); err != nil {
		return nil, err
	}
	p, err := s.project(r, id, access{})
	if err != nil {
		return nil, err
	}
	ctx, now := r.Context(), time.Now().UTC()
	set, err := s.kaisenSettingsOf(ctx, s.db, &p.Project)
	if err != nil {
		return nil, err
	}
	var usd [3]float64
	for i, since := range []time.Time{time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC), now.AddDate(0, 0, -30), kaisen.Midnight(now)} {
		sum, err := kaisen.SpentSince(ctx, s.db, id, since)
		if err != nil {
			return nil, err
		}
		usd[i] = kaisen.Round(sum, 6)
	}
	return &response{status: 200, value: pyjson.Obj{{K: "project_id", V: id}, {K: "month_usd", V: usd[0]}, {K: "last30_usd", V: usd[1]}, {K: "today_usd", V: usd[2]}, {K: "cap_day", V: set.Caps.Day}}}, nil
}

// --- builds ---

func (s *Server) listBuilds(r *request) (*response, error) {
	m := pyval.Query(r.URL.RawQuery)
	id, asked := m.ID("project_id", false, false)
	if err := m.Done(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	ids := []int64{id}
	if asked {
		if _, err := s.project(r, id, access{}); err != nil {
			return nil, err
		}
	} else {
		all, err := store.Memberships(ctx, s.db, r.user.ID)
		if err != nil {
			return nil, err
		}
		ids = nil
		for _, m := range all {
			ids = append(ids, m.ID)
		}
	}
	builds, err := kaisen.Builds(ctx, s.db, ids)
	if err != nil {
		return nil, err
	}
	out, _, err := s.buildsOut(ctx, builds)
	return &response{status: 200, value: out}, err
}

func (s *Server) getBuild(r *request, b ownBuild) (*response, error) { return s.buildNow(r, b.ID, 200) }

// readOutput reads where a build's files go. A null counts as nothing, except for the two choices, where it is wrong.
func readOutput(m *pyval.Model) (c kaisen.OutputChange) {
	flag := func(field string) *bool {
		v, _ := m.Bool(field, false, true)
		return maybe(v, m.Has(field))
	}
	c.Mode, c.Repo, c.Branch = sentText(m, "mode", 16), sentText(m, "repo", 300), sentText(m, "branch", 100)
	c.PushDone, c.OpenPR = flag("push_on_finish"), flag("open_pr")
	c.Auth, c.Token = sentText(m, "auth", 16), sentText(m, "github_token", 500)
	c.ClearToken, _ = m.Bool("clear_github_token", false, false)
	return c
}

// slot refuses one more build in a project that is full. The caller holds the project's lock.
func (s *Server) slot(ctx context.Context, tx *store.Tx, project int64) error {
	n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM kaisen_builds WHERE project_id = ? AND deleted_at IS NULL", project)
	if err == nil && n >= s.cfg.KaisenBuildsMax {
		return fail(403, fmt.Sprintf("This project already has %d builds, the most allowed. Delete one you no longer need.", n))
	}
	return err
}

func (s *Server) createBuild(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	b := ownBuild{Build: &kaisen.Build{CreatedBy: r.user.ID, Output: kaisen.NoOutput}}
	project, asked := m.ID("project_id", false, true)
	b.Name, _ = strip(m, "name", emptyField, pyval.Str{Required: true, Min: 1, Max: kaisen.MaxName})
	b.Brief, _ = strip(m, "brief", emptyField, pyval.Str{Required: true, Min: 1, Max: kaisen.MaxBrief})
	var output kaisen.OutputChange
	m.Sub("output", true, func(m *pyval.Model) { output = readOutput(m) })
	plan, ownPlan := m.Bool("plan_first", false, true)
	b.BrowserErrors, _ = m.Bool("browser_errors", false, false)
	start, ok := m.Bool("start", false, false)
	start = start || !ok
	presses := m.Ints("improve_ids", 20)
	if err := m.Done(); err != nil {
		return nil, err
	}
	p, err := s.targetProject(r, project, asked)
	if err != nil {
		return nil, err
	}
	for _, x := range []struct{ field, text string }{{"name", b.Name}, {"brief", b.Brief}} {
		if err := s.noCredentials(r, x.field, x.text, 0); err != nil {
			return nil, err
		}
	}
	sentOutput, _ := get(r.body, "output").(pyjson.Obj)
	b.ProjectID = p.ID
	ctx, now := r.Context(), time.Now()
	var run int64
	var kind string
	var why any
	if err := s.db.LockProjects(ctx, []int64{p.ID}, func(tx *store.Tx) error {
		if err := s.slot(ctx, tx, p.ID); err != nil {
			return err
		}
		if b.BrowserErrors && !p.BrowserErrors {
			return fail(403, browserErrorsOff)
		}
		set, err := s.kaisenSettingsOf(ctx, tx, p)
		if err != nil {
			return err
		}
		if b.PlanFirst = plan; !ownPlan {
			b.PlanFirst = set.PlanFirst
		}
		if err := b.Output.Set(output, set.Token != "", s.secrets); err != nil {
			return err
		}
		if err := b.Add(ctx, s.db, tx); err != nil {
			return err
		}
		if err := kaisen.Claim(ctx, tx, b.ID, p.ID, r.user.ID, presses, now); err != nil {
			return err
		}
		switch {
		case !start: // it waits for uploads and somebody who presses Build
			return nil
		case set.Key == "":
			why = notStarted
			return nil
		}
		run, kind, err = (&kaisen.Starter{DB: s.db, Tx: tx, Build: b.Build, Project: p, User: r.user.ID, Now: now}).Start(ctx)
		var no kaisen.Refusal
		if errors.As(err, &no) { // the build is there all the same
			why = string(no)
			return nil
		}
		return err
	}); err != nil {
		return nil, refused(err, 422)
	}
	detail := fmt.Sprintf("project=%d", p.ID)
	if b.PlanFirst {
		detail += " plan_first=1"
	}
	s.onBuildAudit(r, "kaisen.build_create", b, detail)
	if run != 0 {
		s.onBuildAudit(r, "kaisen.run", b, fmt.Sprintf("run=%d kind=%s", run, kind))
	}
	if len(sentOutput) > 0 {
		s.onBuildAudit(r, "kaisen.output_update", b, sentFields(sentOutput))
	}
	out, err := s.buildOut(r, b.ID)
	return &response{status: 201, value: append(out, pyjson.KV{K: "start_error", V: why})}, err
}

// get is a field of a body that may be anything.
func get(body any, field string) any {
	o, _ := body.(pyjson.Obj)
	v, _ := o.Get(field)
	return v
}

func (s *Server) deleteBuild(r *request) (*response, error) {
	m := pyval.Query(r.URL.RawQuery)
	withApp, _ := m.Bool("delete_app", false, false)
	b, _, err := s.buildPath(r, "", m.Done())
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	var app *store.App
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) error {
		apps, err := s.buildApps(ctx, tx, b.Build)
		if err != nil {
			return err
		}
		now := store.Now()
		if app = apps[b.ID]; app != nil {
			if withApp && app.Status == "suspended" {
				return fail(403, "This app is suspended by an administrator, so it can't be deleted here. Contact an administrator.")
			}
			gone := store.Time{}
			if withApp {
				gone = now
			}
			if _, err := tx.ExecContext(ctx, "UPDATE apps SET kaisen_build_id = NULL, deleted_at = ? WHERE id = ?", gone, app.ID); err != nil {
				return err
			}
		}
		stays, err := b.LeftBehind(ctx, tx) // it may be an ordinary app by now
		if err != nil {
			return err
		}
		kept := int64(0)
		if stays != nil {
			kept = stays.ID
		}
		return kaisen.Delete(ctx, tx, b.ID, kept, now)
	}); err != nil {
		return nil, err
	}
	withApp = withApp && app != nil
	s.onBuildAudit(r, "kaisen.build_delete", b, "delete_app="+pyStr(withApp))
	if withApp {
		s.db.Audit(ctx, r.user, "", "app.delete", "app", app.ID, "via=kaisen")
	}
	return r.noContent()
}

// needKey refuses what costs money in a project that has no key for the model.
func (s *Server) needKey(ctx context.Context, b ownBuild) error {
	set, err := s.kaisenSettingsOf(ctx, s.db, &b.in.Project)
	if err == nil && set.Key == "" {
		return fail(422, noModelKey)
	}
	return err
}

// unedited refuses a run before it costs anything, if the next push would undo changes that somebody made outside Kaisen. The
// build then moves out.
func (s *Server) unedited(r *request, b ownBuild) error {
	ctx := r.Context()
	set, err := s.kaisenSettingsOf(ctx, s.db, &b.in.Project)
	if err != nil {
		return err
	}
	why, err := kaisen.Edited(ctx, s.db, s.github, b.Build, b.Output.TokenFor(set, s.secrets), r.user.ID)
	if err == nil && why != "" {
		return fail(409, why)
	}
	return err
}

const lookEvery = 10 * time.Minute

// checkBuild is for an open build page, which asks whether the code was changed outside Kaisen. That moves the build out. GitHub is
// asked only now and then.
func (s *Server) checkBuild(r *request, b ownBuild) (*response, error) {
	idle := b.Status != kaisen.Moved && b.Status != "queued" && b.Status != "running" && b.Status != "waiting"
	if idle && s.looked.due(b.ID, time.Now()) {
		var no *Error
		if err := s.unedited(r, b); errors.As(err, &no) && no.Status == 409 {
			now, err := kaisen.BuildByID(r.Context(), s.db, b.ID)
			if err != nil {
				return nil, err
			}
			b.Status = now.Status
		} else if err != nil {
			return nil, err
		}
	}
	return &response{status: 200, value: pyjson.Obj{{K: "moved", V: b.Status == kaisen.Moved}}}, nil
}

// looks remembers when each build's branch was looked at.
type looks struct {
	mu sync.Mutex
	at map[int64]time.Time
}

func (l *looks) due(build int64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if at, ok := l.at[build]; ok && now.Sub(at) < lookEvery {
		return false
	}
	if l.at == nil || len(l.at) > 10000 {
		l.at = map[int64]time.Time{}
	}
	l.at[build] = now
	return true
}

func (s *Server) moveOut(r *request, b ownBuild) (*response, error) {
	if _, err := kaisen.MoveOut(r.Context(), s.db, b.ID, b.ProjectID, ""); err != nil {
		return nil, refused(err, 409)
	}
	s.onBuildAudit(r, "kaisen.move_out", b, fmt.Sprintf("app=%d", b.AppID.Int64))
	return s.buildNow(r, b.ID, 200)
}

// returnBuild takes a build that moved out back into Kaisen.
func (s *Server) returnBuild(r *request, b ownBuild) (*response, error) {
	ctx, branch := r.Context(), ""
	if b.Status == kaisen.Moved {
		set, err := s.kaisenSettingsOf(ctx, s.db, &b.in.Project)
		if err == nil {
			branch, err = kaisen.BranchToReturnTo(ctx, s.db, s.github, b.Build, b.Output.TokenFor(set, s.secrets))
		}
		var no *kaisen.GitHubError
		if errors.As(err, &no) {
			return nil, fail(409, no.Text)
		} else if err != nil {
			return nil, err
		}
	}
	if err := kaisen.ComeBack(ctx, s.db, s.cfg, b.ID, b.ProjectID, branch); err != nil {
		return nil, refused(err, 409)
	}
	s.onBuildAudit(r, "kaisen.return", b, "branch="+branch)
	return s.buildNow(r, b.ID, 200)
}

// movedApp tells the page of an app that has moved out of Kaisen why, and what its owner needs to build an image of their own.
func (s *Server) movedApp(r *request, a *store.App) (*response, error) {
	out, err := kaisen.AppExitView(r.Context(), s.db, s.cfg, a)
	if err == nil && out == nil {
		return nil, fail(404, "This app hasn't moved out of Kaisen.")
	}
	return &response{status: 200, value: out}, err
}

func (s *Server) starter(r *request, tx *store.Tx, b ownBuild) *kaisen.Starter {
	return &kaisen.Starter{DB: s.db, Tx: tx, Build: b.Build, Project: &b.in.Project, User: r.user.ID, Now: time.Now()}
}

func (s *Server) runBuild(r *request, b ownBuild) (*response, error) {
	ctx := r.Context()
	if err := s.needKey(ctx, b); err != nil {
		return nil, err
	}
	if err := s.unedited(r, b); err != nil {
		return nil, err
	}
	var run int64
	var kind string
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) (err error) {
		run, kind, err = s.starter(r, tx, b).Start(ctx)
		return err
	}); err != nil {
		return nil, refused(err, 409)
	}
	s.onBuildAudit(r, "kaisen.run", b, fmt.Sprintf("run=%d kind=%s", run, kind))
	return s.buildNow(r, b.ID, 200)
}

// onRun finds a run of a build and has fn change it, while nobody else can.
func (s *Server) onRun(r *request, fn func(tx *store.Tx, b ownBuild, run *kaisen.Run) error) (b ownBuild, run int64, err error) {
	if b, run, err = s.buildPath(r, "run_id"); err != nil {
		return b, run, err
	}
	ctx := r.Context()
	return b, run, s.lockBuild(ctx, b, func(tx *store.Tx) error {
		x, err := kaisen.RunByID(ctx, tx, run)
		if err != nil {
			return err
		}
		if x == nil || x.BuildID != b.ID {
			return fail(404, noBuildRun)
		}
		return fn(tx, b, x)
	})
}

func (s *Server) interruptRun(r *request) (*response, error) {
	ctx := r.Context()
	b, run, err := s.onRun(r, func(tx *store.Tx, b ownBuild, x *kaisen.Run) error {
		if x.Status != "running" {
			return fail(409, noInterrupt)
		}
		often, err := kaisen.InterruptedOften(ctx, tx, b.ID, time.Now())
		if err != nil {
			return err
		}
		if often {
			return fail(429, "This build was interrupted too often. Wait a while, or let the run finish.")
		}
		done, err := kaisen.Interrupt(ctx, s.db, tx, x, r.user.Email)
		if err == nil && !done {
			return fail(409, noInterrupt)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	s.onBuildAudit(r, "kaisen.interrupt", b, fmt.Sprintf("run=%d", run))
	return s.buildNow(r, b.ID, 200)
}

func (s *Server) stopRun(r *request) (*response, error) {
	b, run, err := s.onRun(r, func(tx *store.Tx, _ ownBuild, x *kaisen.Run) error {
		done, err := kaisen.StopWaiting(r.Context(), s.db, tx, x, r.user.Email)
		if err == nil && !done {
			return fail(409, "That run is not waiting on a question.")
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	s.onBuildAudit(r, "kaisen.stop", b, fmt.Sprintf("run=%d", run))
	return s.buildNow(r, b.ID, 200)
}

// point reads the files of a build's restore point.
func (s *Server) point(ctx context.Context, build, id int64) (map[string]string, error) {
	n, err := store.Count(ctx, s.db, "SELECT COUNT(*) FROM kaisen_snapshots WHERE id = ? AND build_id = ?", id, build)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fail(404, noPoint)
	}
	return s.pointFiles(ctx, id)
}

func (s *Server) pointFiles(ctx context.Context, id int64) (map[string]string, error) {
	files, err := kaisen.SnapshotFiles(ctx, s.db, id)
	if errors.Is(err, kaisen.ErrDamaged) {
		return nil, fail(409, badPoint)
	}
	return files, err
}

func (s *Server) forkBuild(r *request) (*response, error) {
	m, bad := pyval.Body(r.body, r.sent)
	var name string
	var point int64
	var named, old bool
	if bad == nil {
		name, named = strip(m, "name", emptyField, pyval.Str{Nullable: true, Min: 1, Max: kaisen.MaxName})
		point, old = m.ID("snapshot_id", false, true)
		bad = m.Done()
	}
	src, _, err := s.buildPath(r, "", bad)
	if err != nil {
		return nil, err
	}
	if err := s.noCredentials(r, "name", name, src.ID); err != nil {
		return nil, err
	}
	ctx := r.Context()
	var files map[string]string
	if old {
		if files, err = s.point(ctx, src.ID, point); err != nil {
			return nil, err
		}
	}
	b := ownBuild{Build: &kaisen.Build{}}
	if err := s.lockBuild(ctx, src, func(tx *store.Tx) error {
		if err := s.slot(ctx, tx, src.ProjectID); err != nil {
			return err
		}
		if !old {
			last, err := kaisen.LatestRun(ctx, tx, src.ID, false)
			if err != nil {
				return err
			}
			if last.Active() {
				return fail(409, "A run is in progress. Fork from a restore point, or wait for it to finish.")
			}
			if files, err = kaisen.Files(ctx, tx, src.ID); err != nil {
				return err
			}
		}
		if !named {
			name = kaisen.ForkName(src.Name)
		}
		// its runs, secrets, uploads and output stay with the source
		*b.Build = kaisen.Build{ProjectID: src.ProjectID, CreatedBy: r.user.ID, Name: name, Brief: src.Brief, Output: kaisen.NoOutput, UsedWeb: src.UsedWeb, Notes: src.Notes,
			ForkedFrom: sql.NullInt64{Int64: src.ID, Valid: true}, ForkedPoint: sql.NullInt64{Int64: point, Valid: old}}
		if err := b.Add(ctx, s.db, tx); err != nil {
			return err
		}
		return kaisen.Fill(ctx, s.db, tx, b.ID, files, 0)
	}); err != nil {
		return nil, err
	}
	from := "-"
	if old {
		from = pyStr(point)
	}
	s.onBuildAudit(r, "kaisen.fork", b, fmt.Sprintf("from=%d snapshot=%s", src.ID, from))
	return s.buildNow(r, b.ID, 201)
}

const emptyMessage = "Write something first."

func (s *Server) giveFeedback(r *request) (*response, error) {
	m, bad := pyval.Body(r.body, r.sent)
	var text, mode string
	if bad == nil {
		text, _ = strip(m, "text", emptyMessage, pyval.Str{Required: true, Min: 1, Max: kaisen.MaxMessage})
		mode, _ = m.OneOf("mode", false, false, "build", "discuss")
		bad = m.Done()
	}
	b, _, err := s.buildPath(r, "", bad)
	if err != nil {
		return nil, err
	}
	if err := s.noCredentials(r, "feedback", text, b.ID); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if err := s.needKey(ctx, b); err != nil {
		return nil, err
	}
	if mode != "discuss" {
		if err := s.unedited(r, b); err != nil {
			return nil, err
		}
	}
	var run int64
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) error {
		preview := ""
		if mode != "discuss" {
			last, err := kaisen.LatestRun(ctx, tx, b.ID, true)
			if err != nil {
				return err
			}
			if last == nil { // only a fork has something to change before its first run
				files, err := kaisen.FileList(ctx, tx, b.ID)
				if err != nil {
					return err
				}
				if !b.ForkedFrom.Valid || len(files) == 0 {
					return fail(409, "Run the build first, then ask for changes.")
				}
			}
			apps, err := s.buildApps(ctx, tx, b.Build)
			if err != nil {
				return err
			}
			if a := apps[b.ID]; a != nil {
				preview = "https://" + s.hostOf(a)
			}
		}
		run, err = s.starter(r, tx, b).Ask(ctx, mode, text, preview)
		return err
	}); err != nil {
		return nil, refused(err, 409)
	}
	detail := fmt.Sprintf("run=%d kind=feedback", run)
	if mode == "discuss" {
		detail += " mode=discuss"
	}
	s.onBuildAudit(r, "kaisen.run", b, detail)
	return s.buildNow(r, b.ID, 200)
}

func (s *Server) inboxItem(ctx context.Context, q store.Q, b ownBuild, id int64, missing string) (*kaisen.Item, error) {
	i, err := kaisen.ItemByID(ctx, q, id)
	if err == nil && (i == nil || i.Build != b.ID) {
		return nil, fail(404, missing)
	}
	return i, err
}

func (s *Server) answerQuestion(r *request) (*response, error) {
	m, bad := pyval.Body(r.body, r.sent)
	var text string
	if bad == nil {
		text, _ = strip(m, "text", emptyMessage, pyval.Str{Required: true, Min: 1, Max: kaisen.MaxMessage})
		bad = m.Done()
	}
	b, id, err := s.buildPath(r, "item_id", bad)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	const missing = "We can't find that question."
	if _, err := s.inboxItem(ctx, s.db, b, id, missing); err != nil {
		return nil, err
	}
	if err := s.noCredentials(r, "answer", text, b.ID); err != nil {
		return nil, err
	}
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) error {
		i, err := s.inboxItem(ctx, tx, b, id, missing)
		if err != nil {
			return err
		}
		run, err := kaisen.RunByID(ctx, tx, i.RunID.Int64)
		if err != nil {
			return err
		}
		if i.Kind != "question" || i.Status != "open" || run == nil || run.Status != "waiting" {
			return fail(409, "That question was already answered or is no longer waiting.")
		}
		return kaisen.Answer(ctx, tx, run, id, text)
	}); err != nil {
		return nil, err
	}
	return s.buildNow(r, b.ID, 200)
}

func (s *Server) dismissItem(r *request) (*response, error) {
	b, id, err := s.buildPath(r, "item_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	i, err := s.inboxItem(ctx, s.db, b, id, "We can't find that message.")
	if err != nil {
		return nil, err
	}
	if i.Kind == "question" && i.Status == "open" {
		return nil, fail(409, "Answer the question or stop the run; Kaisen is waiting for it.")
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE kaisen_inbox SET status = 'closed' WHERE id = ?", id); err != nil {
		return nil, err
	}
	return s.buildNow(r, b.ID, 200)
}

// --- files and restore points ---

func (s *Server) buildFile(r *request, b ownBuild) (*response, error) {
	const missing = "We can't find that file."
	path, err := kaisen.CleanPath(r.params["path"])
	if err != nil {
		return nil, fail(404, missing)
	}
	ctx := r.Context()
	f, err := kaisen.FileOf(ctx, s.db, b.ID, path)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, fail(404, missing)
	}
	hide, err := s.buildMask(ctx, b)
	if err != nil {
		return nil, err
	}
	return &response{status: 200, value: pyjson.Obj{{K: "path", V: f.Path}, {K: "size", V: f.Size}, {K: "content", V: hide.Hide(f.Text)}, {K: "binary", V: false}, {K: "truncated", V: false}}}, nil
}

func (s *Server) buildMask(ctx context.Context, b ownBuild) (*kaisen.Mask, error) {
	set, err := s.kaisenSettingsOf(ctx, s.db, &b.in.Project)
	if err != nil {
		return nil, err
	}
	return s.maskFor(ctx, set, b.Build)
}

func (s *Server) listSnapshots(r *request, b ownBuild) (*response, error) {
	ctx := r.Context()
	runs, err := kaisen.RunNumbers(ctx, s.db, b.ID)
	if err != nil {
		return nil, err
	}
	all, err := kaisen.Snapshots(ctx, s.db, b.ID)
	out := make([]pyjson.Obj, len(all))
	for i, p := range all {
		var n any
		if at, ok := runs[p.RunID.Int64]; ok {
			n = at
		}
		out[i] = pyjson.Obj{{K: "id", V: p.ID}, {K: "run_id", V: number(p.RunID)}, {K: "run_number", V: n}, {K: "kind", V: p.Kind}, {K: "created_at", V: p.CreatedAt.JSON()},
			{K: "files_count", V: p.Files}, {K: "bytes", V: p.Bytes}}
	}
	return &response{status: 200, value: out}, err
}

func (s *Server) diffOut(ctx context.Context, b ownBuild, from, to string, old, now map[string]string) (*response, error) {
	hide, err := s.buildMask(ctx, b)
	if err != nil {
		return nil, err
	}
	d := kaisen.Compare(old, now, hide)
	changed := make([]pyjson.Obj, len(d.Changed))
	for i, c := range d.Changed {
		changed[i] = pyjson.Obj{{K: "path", V: c.Path}, {K: "diff", V: c.Diff}}
	}
	return &response{status: 200, value: pyjson.Obj{{K: "from", V: from}, {K: "to", V: to}, {K: "added", V: d.Added}, {K: "removed", V: d.Removed}, {K: "changed", V: changed}, {K: "truncated", V: d.Truncated}}}, nil
}

func (s *Server) snapshotDiff(r *request) (*response, error) {
	b, id, err := s.buildPath(r, "snapshot_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	old, err := s.point(ctx, b.ID, id)
	if err != nil {
		return nil, err
	}
	now, err := kaisen.Files(ctx, s.db, b.ID)
	if err != nil {
		return nil, err
	}
	return s.diffOut(ctx, b, "snapshot", "current", old, now)
}

// runDiff compares the restore point of a run's start with the next one, or with the files as they are.
func (s *Server) runDiff(r *request) (*response, error) {
	b, run, err := s.buildPath(r, "run_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	all, err := kaisen.Snapshots(ctx, s.db, b.ID)
	if err != nil {
		return nil, err
	}
	at := -1
	for i, p := range all { // the newest comes first
		if p.RunID.Valid && p.RunID.Int64 == run {
			at = i
		}
	}
	if at < 0 {
		return nil, fail(404, "We can't find a restore point for that run.")
	}
	old, err := s.pointFiles(ctx, all[at].ID)
	if err != nil {
		return nil, err
	}
	var now map[string]string
	if at > 0 {
		now, err = s.pointFiles(ctx, all[at-1].ID)
	} else {
		now, err = kaisen.Files(ctx, s.db, b.ID)
	}
	if err != nil {
		return nil, err
	}
	runs, err := kaisen.RunNumbers(ctx, s.db, b.ID)
	if err != nil {
		return nil, err
	}
	n := "None"
	if at, ok := runs[run]; ok {
		n = pyStr(at)
	}
	return s.diffOut(ctx, b, "before run #"+n, "after run #"+n, old, now)
}

func (s *Server) restoreSnapshot(r *request) (*response, error) {
	b, id, err := s.buildPath(r, "snapshot_id")
	if err != nil {
		return nil, err
	}
	ctx := s.set.Hold(r.Context())
	files, err := s.point(ctx, b.ID, id)
	if err != nil {
		var no *Error
		if !errors.As(err, &no) || no.Status != 409 {
			return nil, err
		}
	}
	broken := err
	var before int64
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) error {
		last, err := kaisen.LatestRun(ctx, tx, b.ID, false)
		if err != nil {
			return err
		}
		if last.Active() {
			return fail(409, "A run is in progress. Wait for it to finish, or answer or stop its question, then restore.")
		}
		if broken != nil {
			return broken
		}
		before, err = kaisen.Restore(ctx, s.db, tx, b.ID, files)
		return err
	}); err != nil {
		return nil, err
	}
	n, kept, shown := len(kaisen.Admit(files)), any(nil), "None"
	if before != 0 {
		kept, shown = before, pyStr(before)
	}
	s.onBuildAudit(r, "kaisen.restore", b, fmt.Sprintf("snapshot=%d files=%d before=%s", id, n, shown))
	missing := []string{}
	if b.in.Uploads && s.set.Bool(ctx, "kaisen_uploads_enabled") {
		now, err := kaisen.Files(ctx, s.db, b.ID)
		if err != nil {
			return nil, err
		}
		have, err := kaisen.Assets(ctx, s.db, b.ID)
		if err != nil {
			return nil, err
		}
		missing = kaisen.Missing(now, have)
	}
	return &response{status: 200, value: pyjson.Obj{{K: "restored", V: true}, {K: "files_count", V: n}, {K: "before_restore_snapshot_id", V: kept}, {K: "missing_uploads", V: missing}}}, nil
}

func (s *Server) downloadBuild(r *request, b ownBuild) (*response, error) {
	ctx := r.Context()
	files, err := kaisen.Files(ctx, s.db, b.ID)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fail(409, "The build has no files yet.")
	}
	runs, err := kaisen.Runs(ctx, s.db, b.ID, 0)
	if err != nil {
		return nil, err
	}
	hide, err := s.buildMask(ctx, b)
	if err != nil {
		return nil, err
	}
	images, err := kaisen.ImageFiles(ctx, s.db, b.ID)
	if err != nil {
		return nil, err
	}
	slices.Reverse(runs)
	data, err := kaisen.Download(b.Build, files, images, runs, hide)
	if err != nil {
		return nil, err
	}
	r.header.Set("Content-Type", "application/gzip")
	r.header.Set("Content-Disposition", `attachment; filename="`+b.Slug+`.tar.gz"`)
	r.header.Set("Cache-Control", "no-store")
	return &response{status: 200, file: data}, nil
}

// bundle gives a preview its code. The token in the address is all it takes, so anything wrong looks the same.
func (s *Server) bundle(r *request) (*response, error) {
	ctx := r.Context()
	if err := s.limit.CheckBundle(ctx, clientIP(r.Request)); err != nil {
		return nil, err
	}
	hash := security.HashAPIKey(r.params["token"])
	b, err := kaisen.BundleOf(ctx, s.db, hash)
	if err != nil {
		return nil, err
	}
	if b == nil || subtle.ConstantTimeCompare([]byte(b.Hash), []byte(hash)) != 1 {
		return nil, fail(404, noPage)
	}
	r.header.Set("Content-Type", "application/gzip")
	r.header.Set("X-Bundle-SHA256", b.SHA256)
	r.header.Set("Cache-Control", "no-store")
	return &response{status: 200, file: b.Data}, nil
}

// --- what people set for a build ---

func (s *Server) putInstructions(r *request) (*response, error) {
	m, bad := pyval.Body(r.body, r.sent)
	var text string
	if bad == nil {
		text, _ = m.Str("text", pyval.Str{Required: true, Max: 2 * kaisen.MaxInstructions})
		bad = m.Done()
	}
	b, _, err := s.buildPath(r, "", bad)
	if err != nil {
		return nil, err
	}
	if text, err = kaisen.CheckInstructions(text); err != nil {
		return nil, refused(err, 422)
	}
	if err := s.noCredentials(r, "instructions", text, b.ID); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if text != b.Notes.Text.String {
		b.Notes = kaisen.Instructions{Text: sql.NullString{String: text, Valid: text != ""}, By: sql.NullInt64{Int64: r.user.ID, Valid: true}, At: store.Now()}
		if _, err := s.db.ExecContext(ctx, "UPDATE kaisen_builds SET instructions = ?, instructions_by = ?, instructions_at = ? WHERE id = ?", b.Notes.Text, b.Notes.By, b.Notes.At, b.ID); err != nil {
			return nil, err
		}
		s.onBuildAudit(r, "kaisen.instructions.update", b, fmt.Sprintf("scope=build length=%d", len([]rune(text))))
		if b.Build, err = kaisen.BuildByID(ctx, s.db, b.ID); err != nil {
			return nil, err
		}
	}
	set, err := s.kaisenSettingsOf(ctx, s.db, &b.in.Project)
	if err != nil {
		return nil, err
	}
	out, err := s.instructionsOut(ctx, set, b.Build)
	return &response{status: 200, value: out}, err
}

func (s *Server) listBuildSecrets(r *request, b ownBuild) (*response, error) {
	out, err := s.buildSecretsOut(r.Context(), b.ID)
	return &response{status: 200, value: out}, err
}

func (s *Server) secretsChanged(ctx context.Context, b ownBuild, later bool) (*response, error) {
	out, err := s.buildSecretsOut(ctx, b.ID)
	return &response{status: 200, value: pyjson.Obj{{K: "secrets", V: out}, {K: "applies_on_next_deploy", V: later}}}, err
}

func (s *Server) putBuildSecret(r *request) (*response, error) {
	m, bad := pyval.Body(r.body, r.sent)
	var value string
	if bad == nil {
		value, _ = m.Str("value", pyval.Str{Required: true, Max: kaisen.MaxSecretValue})
		bad = m.Done()
	}
	b, _, err := s.buildPath(r, "", bad)
	if err != nil {
		return nil, err
	}
	name, ctx := r.params["name"], r.Context()
	const usedWeb = "This build used web search or fetch, so it can't take build secrets. Start a new build without web access."
	if b.UsedWeb {
		return nil, fail(409, usedWeb)
	}
	if err := s.noCredentials(r, "secret_name", name, b.ID); err != nil {
		return nil, err
	}
	var created bool
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) (err error) {
		if b.UsedWeb { // since a moment ago
			return fail(409, usedWeb)
		}
		created, err = kaisen.PutSecret(ctx, s.db, tx, s.secrets, b.ID, name, value, r.user.ID)
		return err
	}); err != nil {
		return nil, refused(err, 422)
	}
	s.onBuildAudit(r, "kaisen.secret_set", b, "name="+name+" created="+pyStr(created))
	return s.secretsChanged(ctx, b, true)
}

func (s *Server) deleteBuildSecret(r *request, b ownBuild) (*response, error) {
	name, ctx := r.params["name"], r.Context()
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM kaisen_secrets WHERE build_id = ? AND name = ? AND name NOT IN (?, ?)", b.ID, name, kaisen.AdminSecret, kaisen.TestSecret)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fail(404, "We can't find that secret.")
		}
		apps, err := s.buildApps(ctx, tx, b.Build)
		if err != nil {
			return err
		}
		a := apps[b.ID]
		if a == nil || a.Status == "suspended" {
			return nil
		}
		// the running preview loses it too
		if res, err = tx.ExecContext(ctx, "DELETE FROM app_env_vars WHERE app_id = ? AND `key` = ? AND is_secret = TRUE", a.ID, name); err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE apps SET "+store.Requeue+", status_detail = NULL WHERE id = ? AND status != 'suspended'", a.ID)
		return err
	}); err != nil {
		return nil, err
	}
	s.onBuildAudit(r, "kaisen.secret_delete", b, "name="+name)
	return s.secretsChanged(ctx, b, false)
}

// foundationAdmin shows the first sign-in of an app that was built on the foundation: to the build's creator, on a web login. A
// leaked key must not read it.
func (s *Server) foundationAdmin(r *request, b ownBuild) (*response, error) {
	switch {
	case b.CreatedBy != r.user.ID:
		return nil, fail(403, "Only the person who created this build can see its admin password.")
	case r.viaKey:
		return nil, fail(403, "Showing the admin password needs a web login, not an API key.")
	}
	ctx := r.Context()
	f, err := s.foundationOf(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	password, err := kaisen.OwnSecret(ctx, s.db, s.secrets, b.ID, kaisen.AdminSecret)
	if err != nil {
		return nil, err
	}
	if !f.On || password == "" {
		return nil, fail(404, "This build has no foundation admin password yet. Deploy the preview first.")
	}
	s.onBuildAudit(r, "kaisen.foundation_admin_reveal", b, "via=web")
	r.header.Set("Cache-Control", "no-store")
	return &response{status: 200, value: pyjson.Obj{{K: "username", V: kaisen.AdminUsername}, {K: "password", V: password}}}, nil
}

func (s *Server) getOutput(r *request, b ownBuild) (*response, error) {
	set, err := s.kaisenSettingsOf(r.Context(), s.db, &b.in.Project)
	if err != nil {
		return nil, err
	}
	return &response{status: 200, value: b.Output.View(set, s.secrets)}, nil
}

func (s *Server) putOutput(r *request) (*response, error) {
	m, bad := pyval.Body(r.body, r.sent)
	var c kaisen.OutputChange
	if bad == nil {
		c = readOutput(m)
		bad = m.Done()
	}
	b, _, err := s.buildPath(r, "", bad)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) error {
		set, err := s.kaisenSettingsOf(ctx, tx, &b.in.Project)
		if err != nil {
			return err
		}
		if err := b.Output.Set(c, set.Token != "", s.secrets); err != nil {
			return err
		}
		return b.Output.Save(ctx, tx, b.ID)
	}); err != nil {
		return nil, refused(err, 422)
	}
	s.onBuildAudit(r, "kaisen.output_update", b, sentFields(r.body))
	return s.getOutput(r, b)
}

func (s *Server) getBrowserErrors(_ *request, b ownBuild) (*response, error) {
	return &response{status: 200, value: browserErrorsOut(b.Build, &b.in.Project)}, nil
}

func (s *Server) putBrowserErrors(r *request) (*response, error) {
	m, bad := pyval.Body(r.body, r.sent)
	var on bool
	if bad == nil {
		on, _ = m.Bool("enabled", true, false)
		bad = m.Done()
	}
	b, _, err := s.buildPath(r, "", bad)
	if err != nil {
		return nil, err
	}
	if on && !b.in.BrowserErrors {
		return nil, fail(403, browserErrorsOff)
	}
	if _, err := s.db.ExecContext(r.Context(), "UPDATE kaisen_builds SET browser_errors = ? WHERE id = ?", on, b.ID); err != nil {
		return nil, err
	}
	b.BrowserErrors = on
	s.onBuildAudit(r, "kaisen.browser_errors_update", b, "enabled="+pyStr(on))
	return s.getBrowserErrors(r, b)
}
