package httpapi

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// What the API shows of Kaisen's builds. Port of the views in app/routers/kaisen.py.

const browserErrorsOff = "Browser errors aren't enabled for this project. A platform administrator can turn them on."

func (s *Server) kaisenSettingsOf(ctx context.Context, q store.Q, p *store.Project) (*kaisen.Settings, error) {
	return kaisen.LoadSettings(ctx, q, s.secrets, p)
}

// maskFor hides everything secret about a build.
func (s *Server) maskFor(ctx context.Context, set *kaisen.Settings, b *kaisen.Build) (*kaisen.Mask, error) {
	all, err := kaisen.MaskFor(ctx, s.db, s.secrets, set, []string{s.cfg.SecretKey, s.cfg.FernetKey}, b)
	return all[b.ID], err
}

// emailOf is the address of an account, or nil.
func (s *Server) emailOf(ctx context.Context, id sql.NullInt64) (any, error) {
	if !id.Valid {
		return nil, nil
	}
	all, err := s.emails(ctx, []int64{id.Int64})
	return all[id.Int64], err
}

// buildApps finds the apps of builds. One that was moved to another project is no longer the build's.
func (s *Server) buildApps(ctx context.Context, q store.Q, builds ...*kaisen.Build) (map[int64]*store.App, error) {
	var ids []int64
	for _, b := range builds {
		if b.AppID.Valid {
			ids = append(ids, b.AppID.Int64)
		}
	}
	out := map[int64]*store.App{}
	if len(ids) == 0 {
		return out, nil
	}
	in, args := store.In(ids)
	apps, err := store.Apps(ctx, q, "deleted_at IS NULL AND id IN "+in, args...)
	for _, b := range builds {
		for _, a := range apps {
			if a.ID == b.AppID.Int64 && a.BuildID.Int64 == b.ID && a.ProjectID.Int64 == b.ProjectID {
				out[b.ID] = a
			}
		}
	}
	return out, err
}

func (s *Server) hostOf(a *store.App) string { return a.Hostname + "." + s.cfg.AppDomain }

// buildsOut lists builds. All of them may have their app shown, so app is kept for the detail.
func (s *Server) buildsOut(ctx context.Context, builds []*kaisen.Build) (out []pyjson.Obj, apps map[int64]*store.App, err error) {
	ids, people := make([]int64, len(builds)), make([]int64, len(builds))
	for i, b := range builds {
		ids[i], people[i] = b.ID, b.CreatedBy
	}
	heads, err := kaisen.Heads(ctx, s.db, ids)
	if err != nil {
		return nil, nil, err
	}
	emails, err := s.emails(ctx, people)
	if err != nil {
		return nil, nil, err
	}
	if apps, err = s.buildApps(ctx, s.db, builds...); err != nil {
		return nil, nil, err
	}
	out = make([]pyjson.Obj, len(builds))
	for i, b := range builds {
		var id, host, status, broke, creator any
		if a := apps[b.ID]; a != nil {
			id, host, status = a.ID, s.hostOf(a), a.Status
		}
		h := heads[b.ID]
		if h.Error.String != "" && (h.Status.String == "error" || h.Status.String == "stopped") {
			p := &store.Project{ID: b.ProjectID} // only its keys matter here
			set, err := s.kaisenSettingsOf(ctx, s.db, p)
			if err != nil {
				return nil, nil, err
			}
			hide, err := s.maskFor(ctx, set, b)
			if err != nil {
				return nil, nil, err
			}
			broke = hide.Hide(h.Error.String)
		}
		if email := emails[b.CreatedBy]; email != nil {
			creator = pyjson.Obj{{K: "id", V: b.CreatedBy}, {K: "email", V: email}}
		}
		out[i] = pyjson.Obj{{K: "id", V: b.ID}, {K: "project_id", V: b.ProjectID}, {K: "name", V: b.Name}, {K: "slug", V: b.Slug}, {K: "status", V: b.Status}, {K: "app_id", V: id},
			{K: "app_hostname", V: host}, {K: "app_status", V: status}, {K: "file_count", V: h.Files}, {K: "cost_usd", V: kaisen.Round(h.Cost, 6)}, {K: "last_run_at", V: h.RunAt.JSON()},
			{K: "last_error", V: broke}, {K: "open_questions", V: h.Questions}, {K: "created_by", V: creator}, {K: "created_at", V: b.CreatedAt.JSON()}, {K: "forked_from_id", V: number(b.ForkedFrom)},
			{K: "plan_first", V: b.PlanFirst}, {K: "browser_errors", V: b.BrowserErrors}}
	}
	return out, apps, nil
}

func (s *Server) instructionsOut(ctx context.Context, set *kaisen.Settings, b *kaisen.Build) (pyjson.Obj, error) {
	theirs, err := s.emailOf(ctx, set.Notes.By)
	if err != nil {
		return nil, err
	}
	own, err := s.emailOf(ctx, b.Notes.By)
	return pyjson.Obj{{K: "project", V: set.Notes.Text.String}, {K: "project_updated_at", V: set.Notes.At.JSON()}, {K: "project_updated_by", V: theirs}, {K: "build", V: b.Notes.Text.String},
		{K: "build_updated_at", V: b.Notes.At.JSON()}, {K: "build_updated_by", V: own}, {K: "max", V: kaisen.MaxInstructions}}, err
}

func (s *Server) buildSecretsOut(ctx context.Context, build int64) ([]pyjson.Obj, error) {
	all, err := kaisen.Secrets(ctx, s.db, build)
	out := make([]pyjson.Obj, len(all))
	for i, x := range all {
		out[i] = pyjson.Obj{{K: "name", V: x.Name}, {K: "value", V: masked}, {K: "updated_at", V: x.UpdatedAt.JSON()}}
	}
	return out, err
}

func browserErrorsOut(b *kaisen.Build, p *store.Project) pyjson.Obj {
	var why any
	if !p.BrowserErrors {
		why = browserErrorsOff
	}
	return pyjson.Obj{{K: "browser_errors", V: b.BrowserErrors}, {K: "browser_errors_project_enabled", V: p.BrowserErrors}, {K: "browser_errors_enabled", V: b.BrowserErrors && p.BrowserErrors},
		{K: "browser_errors_disabled_reason", V: why}, {K: "browser_errors_static_only", V: true}}
}

// forkedOut says where a fork came from. The names of the source's secrets are there to be filled in again, never the values.
func (s *Server) forkedOut(ctx context.Context, b *kaisen.Build) (any, error) {
	if !b.ForkedFrom.Valid {
		return nil, nil
	}
	src, err := kaisen.BuildByID(ctx, s.db, b.ForkedFrom.Int64)
	if err != nil {
		return nil, err
	}
	name, names := any(nil), []string{}
	if src != nil && !src.DeletedAt.Valid && src.ProjectID == b.ProjectID {
		all, err := kaisen.Secrets(ctx, s.db, src.ID)
		if err != nil {
			return nil, err
		}
		for _, x := range all {
			names = append(names, x.Name)
		}
		name = src.Name
	}
	return pyjson.Obj{{K: "id", V: b.ForkedFrom.Int64}, {K: "name", V: name}, {K: "snapshot_id", V: number(b.ForkedPoint)}, {K: "secret_names", V: names}}, nil
}

// foundationOf reads how a build uses the app foundation.
func (s *Server) foundationOf(ctx context.Context, build int64) (kaisen.Foundation, error) {
	text, err := kaisen.FileText(ctx, s.db, build, "kaisen.json")
	return kaisen.ParseFoundation(text.String), err
}

func (s *Server) foundationOut(ctx context.Context, b *kaisen.Build) (any, error) {
	f, err := s.foundationOf(ctx, b.ID)
	if err != nil || !f.On && !f.Invalid {
		return nil, err
	}
	password, err := kaisen.OwnSecret(ctx, s.db, s.secrets, b.ID, kaisen.AdminSecret)
	roles := f.Roles
	if roles == nil {
		roles = []any{}
	}
	return pyjson.Obj{{K: "enabled", V: f.On}, {K: "version", V: f.Version}, {K: "signup", V: f.Signup}, {K: "roles", V: roles}, {K: "admin_username", V: kaisen.AdminUsername},
		{K: "password_ready", V: password != ""}, {K: "reveal_path", V: "/kaisen/builds/" + pyStr(b.ID) + "/foundation-admin"}}, err
}

func (s *Server) buildUploadsOut(ctx context.Context, b *kaisen.Build, p *store.Project) (pyjson.Obj, error) {
	all, err := kaisen.Assets(ctx, s.db, b.ID)
	if err != nil {
		return nil, err
	}
	bundled, err := kaisen.BundledAt(ctx, s.db, b.ID)
	u := kaisen.Tally(all)
	changed := b.AppID.Valid && (!bundled.Valid || u.Newest.Valid && u.Newest.After(bundled.Time))
	out := pyjson.Obj{{K: "count", V: len(all)}, {K: "asset_count", V: u.Images}, {K: "reference_count", V: len(all) - u.Images}, {K: "asset_bytes", V: u.ImageBytes}, {K: "ref_bytes", V: u.ReferenceBytes},
		{K: "max_files", V: kaisen.MaxUploads}, {K: "asset_limit_bytes", V: kaisen.MaxImageBytes}, {K: "ref_limit_bytes", V: kaisen.MaxReferenceBytes}, {K: "changed_since_deploy", V: changed}}
	return append(out, kaisen.Uploads(p.Uploads, s.set.Bool(ctx, "kaisen_uploads_enabled"))...), err
}

func hiddenText(hide *kaisen.Mask, v sql.NullString) any {
	if v.String == "" {
		return nil
	}
	return hide.Hide(v.String)
}

func (s *Server) runsOut(ctx context.Context, build int64, hide *kaisen.Mask) ([]pyjson.Obj, error) {
	runs, err := kaisen.Runs(ctx, s.db, build, 10)
	if err != nil {
		return nil, err
	}
	points, err := kaisen.Snapshots(ctx, s.db, build)
	if err != nil {
		return nil, err
	}
	hangs, err := kaisen.ItemsOf(ctx, s.db, build, "hang")
	out := make([]pyjson.Obj, len(runs))
	for i, r := range runs {
		notes := []pyjson.Obj{}
		for _, h := range hangs {
			if h.RunID.Valid && h.RunID.Int64 == r.ID {
				notes = append(notes, pyjson.Obj{{K: "text", V: hide.Hide(h.Text)}, {K: "at", V: h.CreatedAt.JSON()}})
			}
		}
		var asked, transcript any
		if text := r.Request(); text != nil {
			asked = hide.Hide(*text)
		}
		if len(r.Messages) > 0 {
			lines := []pyjson.Obj{}
			for _, l := range hide.Transcript(r.Messages) {
				lines = append(lines, pyjson.Obj{{K: "role", V: l.Role}, {K: "text", V: l.Text}})
			}
			transcript = lines
		}
		mode := r.Mode
		if mode == "" {
			mode = "build"
		}
		step, tool := r.Messages.Progress()
		changed := slices.ContainsFunc(points, func(p *kaisen.Snapshot) bool { return p.RunID.Valid && p.RunID.Int64 == r.ID })
		out[i] = pyjson.Obj{{K: "id", V: r.ID}, {K: "kind", V: r.Kind}, {K: "mode", V: mode}, {K: "status", V: r.Status}, {K: "has_diff", V: changed}, {K: "request", V: asked},
			{K: "summary", V: hiddenText(hide, r.Summary)}, {K: "suggestions", V: r.Suggested(hide)}, {K: "error", V: hiddenText(hide, r.Error)}, {K: "cost_usd", V: kaisen.Round(r.Cost, 6)},
			{K: "step", V: step}, {K: "last_tool", V: tool}, {K: "context_resets", V: r.Messages.Resets()}, {K: "hang_retries", V: r.HangRetries}, {K: "error_reason", V: nullable(r.Reason)},
			{K: "notes", V: notes}, {K: "review", V: r.ReviewView(hide)}, {K: "packages", V: r.PackagesView(hide)}, {K: "started_at", V: r.CreatedAt.JSON()}, {K: "finished_at", V: r.FinishedAt.JSON()},
			{K: "transcript", V: transcript}, {K: "transcript_trimmed", V: len(r.Messages) == 0 && r.Ended()}}
	}
	return out, err
}

func (s *Server) inboxOut(ctx context.Context, b *kaisen.Build, hide *kaisen.Mask) ([]pyjson.Obj, error) {
	items, err := kaisen.Inbox(ctx, s.db, b.ID)
	if err != nil {
		return nil, err
	}
	plan, err := kaisen.PlanItem(ctx, s.db, b)
	out := make([]pyjson.Obj, len(items))
	for i, x := range items {
		out[i] = pyjson.Obj{{K: "id", V: x.ID}, {K: "kind", V: x.Kind}, {K: "text", V: hide.Hide(x.Text)}, {K: "status", V: x.Status}, {K: "plan_confirm", V: x.ID == plan},
			{K: "answer", V: hiddenText(hide, x.Answer)}, {K: "created_at", V: x.CreatedAt.JSON()}}
	}
	return out, err
}

func (s *Server) pushOut(ctx context.Context, build int64, now time.Time) (any, error) {
	p, err := kaisen.LatestPush(ctx, s.db, build, now)
	if p == nil {
		return nil, err
	}
	return pushView(p), err
}

func pushView(p *kaisen.Push) pyjson.Obj {
	return pyjson.Obj{{K: "id", V: p.ID}, {K: "build_id", V: p.Build}, {K: "status", V: p.Status}, {K: "message", V: nullable(p.Message)}, {K: "error_code", V: nullable(p.Code)}, {K: "url", V: nullable(p.URL)},
		{K: "pr_url", V: nullable(p.PR)}, {K: "created_at", V: p.CreatedAt.JSON()}, {K: "finished_at", V: p.FinishedAt.JSON()}}
}

// buildOut is everything about one build, as it is now.
func (s *Server) buildOut(r *request, id int64) (pyjson.Obj, error) {
	ctx, now := s.set.Hold(r.Context()), time.Now().UTC()
	b, err := kaisen.BuildByID(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	p, err := store.LiveProject(ctx, s.db, b.ProjectID)
	if err != nil {
		return nil, err
	}
	if p == nil { // deleted a moment ago
		return nil, fail(404, noBuild)
	}
	rows, apps, err := s.buildsOut(ctx, []*kaisen.Build{b})
	if err != nil {
		return nil, err
	}
	set, err := s.kaisenSettingsOf(ctx, s.db, p)
	if err != nil {
		return nil, err
	}
	hide, err := s.maskFor(ctx, set, b)
	if err != nil {
		return nil, err
	}
	files, err := kaisen.FileList(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	listed := make([]pyjson.Obj, len(files))
	for i, f := range files {
		listed[i] = pyjson.Obj{{K: "path", V: f.Path}, {K: "size", V: f.Size}}
	}
	var app, tests any
	if a := apps[id]; a != nil {
		views, err := store.Views(ctx, s.db, []*store.App{a})
		if err != nil {
			return nil, err
		}
		app = pyjson.Obj{{K: "id", V: a.ID}, {K: "name", V: a.Name}, {K: "hostname", V: s.hostOf(a)}, {K: "status", V: a.Status}, {K: "updating", V: views[0].Updating()}}
	}
	if t := b.TestStatus.String; t != "" && t != "pending" {
		tests = pyjson.Obj{{K: "status", V: t}, {K: "ran_at", V: b.TestedAt.JSON()}, {K: "tail", V: hide.Hide(b.TestTail.String)}}
	}
	month, err := kaisen.SpentSince(ctx, s.db, p.ID, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		return nil, err
	}
	last30, err := kaisen.SpentSince(ctx, s.db, p.ID, now.AddDate(0, 0, -30))
	if err != nil {
		return nil, err
	}
	out := rows[0]
	cost := out[slices.IndexFunc(out, func(kv pyjson.KV) bool { return kv.K == "cost_usd" })].V
	spend := pyjson.Obj{{K: "build_usd", V: cost}, {K: "cap_build", V: set.Caps.Build}, {K: "month_usd", V: kaisen.Round(month, 6)}, {K: "last30_usd", V: kaisen.Round(last30, 6)}}
	out[len(out)-1].V = browserErrorsOut(b, p) // the list has only the switch
	is := func(v any) func() (any, error) { return func() (any, error) { return v, nil } }
	for _, part := range []struct {
		name string
		make func() (any, error)
	}{
		{"brief", is(b.Brief)},
		{"instructions", func() (any, error) { return s.instructionsOut(ctx, set, b) }},
		{"forked_from", func() (any, error) { return s.forkedOut(ctx, b) }},
		{"files", is(listed)},
		{"runs", func() (any, error) { return s.runsOut(ctx, id, hide) }},
		{"inbox", func() (any, error) { return s.inboxOut(ctx, b, hide) }},
		{"app", is(app)},
		{"spend", is(spend)},
		{"output", is(b.Output.View(set, s.secrets))},
		{"moved", func() (any, error) { return b.ExitView(ctx, s.db, s.cfg) }},
		{"push", func() (any, error) { return s.pushOut(ctx, id, now) }},
		{"tests", is(tests)},
		{"secrets", func() (any, error) { return s.buildSecretsOut(ctx, id) }},
		{"has_anthropic_key", is(set.Key != "")},
		{"snapshots_kept", is(kaisen.SnapshotsKept)},
		{"uploads", func() (any, error) { return s.buildUploadsOut(ctx, b, p) }},
		{"foundation", func() (any, error) { return s.foundationOut(ctx, b) }},
		{"can_run", is(r.scope != "read")},
	} {
		v, err := part.make()
		if err != nil {
			return nil, err
		}
		out = append(out, pyjson.KV{K: part.name, V: v})
	}
	return out, nil
}

// buildNow answers with a build as it is now.
func (s *Server) buildNow(r *request, id int64, status int) (*response, error) {
	out, err := s.buildOut(r, id)
	return &response{status: status, value: out}, err
}
