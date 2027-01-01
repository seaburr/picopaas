package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Files for a build, and what administrators can do about them. Port of app/routers/kaisen_uploads.py. The body of an upload is
// the file itself. Everybody in a project can always see and delete its uploads; adding one needs the project's switch and the
// platform's.

const (
	noUpload      = "We can't find that upload."
	noProjectHere = "We can't find that project."
	runGoesOn     = "Wait for the current run to finish or stop it first."
	maxUploadMB   = kaisen.MaxUpload >> 20

	// A browser that opens an upload gets no script, no request and no page of ours to run in.
	uploadPolicy = "default-src 'none'; sandbox"
	svgPolicy    = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox"
)

func (s *Server) listUploads(r *request, b ownBuild) (*response, error) {
	ctx := r.Context()
	all, err := kaisen.Assets(ctx, s.db, b.ID)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(all))
	for i, a := range all {
		out[i] = a.View()
	}
	quota, err := kaisen.QuotaOf(ctx, s.db, b.Build, r.user.ID)
	facts := kaisen.Uploads(b.in.Uploads, s.set.Bool(ctx, "kaisen_uploads_enabled"))
	notice, _ := facts.Get("uploads_notice")
	return &response{status: 200, value: append(pyjson.Obj{{K: "uploads", V: out}, {K: "quota", V: quota.View()}, {K: "notice", V: notice}}, facts...)}, err
}

// uploadTo does what comes before the file is read: the build, the switches, and the limit, which counts refused files too.
func (s *Server) uploadTo(r *request, id int64) (ownBuild, error) {
	b, err := s.build(r, id)
	if err != nil {
		return b, err
	}
	if !s.set.Bool(r.Context(), "kaisen_uploads_enabled") {
		return b, fail(403, kaisen.UploadsOff)
	}
	if !b.in.Uploads {
		return b, fail(403, kaisen.UploadsNotAllowed)
	}
	return b, s.limit.CheckUpload(r.Context(), clientIP(r.Request), r.user.ID, b.ProjectID)
}

// refusedUpload turns a broken rule into an answer. The audit log gets its class, never the file.
func (s *Server) refusedUpload(r *request, b ownBuild, err error) error {
	var no *kaisen.Refused
	if !errors.As(err, &no) {
		return err
	}
	if !no.Quiet() {
		s.onBuildAudit(r, "kaisen.upload_rejected", b, "reason="+no.Reason)
	}
	return fail(no.Status, no.Text)
}

func (s *Server) checkDescription(r *request, b ownBuild, text string) error {
	if hit := kaisen.Scan(text, false); hit != nil {
		return s.refusedUpload(r, b, &kaisen.Refused{Status: 422, Text: "The description looks like it contains " + hit.Kind + ". Remove it.", Reason: "secret"})
	}
	return nil
}

func readUpload(r *http.Request) ([]byte, error) {
	const advice = " The most allowed is %d MB; make it smaller and try again."
	if r.ContentLength > kaisen.MaxUpload {
		return nil, fail(413, fmt.Sprintf("That file is %.1f MB."+advice, float64(r.ContentLength)/(1<<20), maxUploadMB))
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, kaisen.MaxUpload+1))
	if err != nil {
		return nil, fail(400, "The file didn't arrive completely. Try again.")
	}
	if len(data) > kaisen.MaxUpload {
		return nil, fail(413, fmt.Sprintf("That file is too large."+advice, maxUploadMB))
	}
	return data, nil
}

func (s *Server) noRunNow(ctx context.Context, q store.Q, b ownBuild) error {
	last, err := kaisen.LatestRun(ctx, q, b.ID, false)
	if err == nil && last.Active() {
		return fail(409, runGoesOn)
	}
	return err
}

func (s *Server) buildUpload(ctx context.Context, q store.Q, b ownBuild, id int64) (*kaisen.Asset, error) {
	a, err := kaisen.AssetByID(ctx, q, b.ID, id)
	if err == nil && a == nil {
		return nil, fail(404, noUpload)
	}
	return a, err
}

func (s *Server) createUpload(r *request) (*response, error) {
	id, e1 := r.id("build_id")
	var b ownBuild
	if e1 == nil {
		var err error
		if b, err = s.uploadTo(r, id); err != nil {
			return nil, err
		}
	}
	q := pyval.Query(r.URL.RawQuery)
	kind, _ := q.Str("kind", pyval.Str{Required: true})
	description, _ := q.Str("description", pyval.Str{Max: 2000})
	filename, _ := q.Str("filename", pyval.Str{Max: 300})
	if err := pyval.Join(e1, q.Done()); err != nil {
		return nil, err
	}
	if kind != "asset" && kind != "reference" {
		return nil, fail(422, "kind must be one of: "+strings.Join(kaisen.UploadKinds, ", ")+".")
	}
	if err := s.checkDescription(r, b, description); err != nil {
		return nil, err
	}
	data, err := readUpload(r.Request)
	if err != nil {
		return nil, err
	}
	return s.storeUpload(r, b, kaisen.Upload{Kind: kind, Filename: filename, Data: data}, &description, 0)
}

func (s *Server) replaceUpload(r *request) (*response, error) {
	id, e1 := r.id("build_id")
	var b ownBuild
	if e1 == nil {
		var err error
		if b, err = s.uploadTo(r, id); err != nil {
			return nil, err
		}
	}
	upload, e2 := r.id("upload_id")
	q := pyval.Query(r.URL.RawQuery)
	var description *string
	if v, ok := q.Str("description", pyval.Str{Max: 2000}); ok {
		description = &v
	}
	filename, _ := q.Str("filename", pyval.Str{Max: 300})
	if err := pyval.Join(e1, e2, q.Done()); err != nil {
		return nil, err
	}
	ctx := r.Context()
	a, err := s.buildUpload(ctx, s.db, b, upload)
	if err != nil {
		return nil, err
	}
	if err := s.noRunNow(ctx, s.db, b); err != nil {
		return nil, err
	}
	if description != nil {
		if err := s.checkDescription(r, b, *description); err != nil {
			return nil, err
		}
	}
	data, err := readUpload(r.Request)
	if err != nil {
		return nil, err
	}
	return s.storeUpload(r, b, kaisen.Upload{Kind: a.Kind, Filename: filename, Data: data}, description, upload)
}

// storeUpload checks a file and stores it, as a new upload or instead of the one with this id. The image service may take
// seconds, so nothing is locked until it has answered.
func (s *Server) storeUpload(r *request, b ownBuild, u kaisen.Upload, description *string, instead int64) (*response, error) {
	ctx := r.Context()
	a, notes, err := s.images.Check(ctx, u, func(hash string) (bool, error) { return kaisen.IsBlocked(ctx, s.db, hash) })
	if err == nil {
		err = s.lockBuild(ctx, b, func(tx *store.Tx) error {
			var old *kaisen.Asset
			if instead != 0 {
				var err error
				if old, err = s.buildUpload(ctx, tx, b, instead); err != nil {
					return err
				}
				if a.Ext != old.Ext {
					return &kaisen.Refused{Status: 415, Text: "A replacement must be the same type (" + old.Ext + "). Delete the file and upload the new one.", Reason: "type"}
				}
				if err := s.noRunNow(ctx, tx, b); err != nil { // one may have started since
					return err
				}
			}
			quota, err := kaisen.QuotaOf(ctx, tx, b.Build, r.user.ID)
			if err != nil {
				return err
			}
			if err := quota.Allow(ctx, tx, u.Kind, a.Size, r.user.ID, old); err != nil {
				return err
			}
			if old == nil {
				a.Build, a.Description = b.ID, kaisen.CleanDescription(*description)
				a.CreatedBy.Int64, a.CreatedBy.Valid = r.user.ID, true
				return a.Add(ctx, s.db, tx, u.Filename)
			}
			old.MIME, old.Size, old.SHA256, old.Received, old.Width, old.Height, old.Data = a.MIME, a.Size, a.SHA256, a.Received, a.Width, a.Height, a.Data
			if u.Filename != "" {
				old.Original = a.Original
			}
			if description != nil {
				old.Description = kaisen.CleanDescription(*description)
			}
			a = old
			return old.Replace(ctx, tx)
		})
	}
	if err != nil {
		return nil, s.refusedUpload(r, b, err)
	}
	action, status := "kaisen.upload_add", 201
	if instead != 0 {
		action, status = "kaisen.upload_replace", 200
	}
	s.onBuildAudit(r, action, b, fmt.Sprintf("path=%s kind=%s size=%d sha256=%s", a.Path, a.Kind, a.Size, a.Short()))
	return &response{status: status, value: append(a.View(), pyjson.KV{K: "notes", V: notes})}, nil
}

func (s *Server) describeUpload(r *request) (*response, error) {
	m, bad := pyval.Body(r.body, r.sent)
	var text string
	if bad == nil {
		text, _ = m.Str("description", pyval.Str{Required: true, Max: kaisen.MaxDescription})
		bad = m.Done()
	}
	b, id, err := s.buildPath(r, "upload_id", bad)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	a, err := s.buildUpload(ctx, s.db, b, id)
	if err != nil {
		return nil, err
	}
	if err := s.checkDescription(r, b, text); err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE kaisen_assets SET description = ?, updated_at = ? WHERE id = ?", kaisen.CleanDescription(text), store.Now(), id); err != nil {
		return nil, err
	}
	if a, err = s.buildUpload(ctx, s.db, b, id); err != nil {
		return nil, err
	}
	s.onBuildAudit(r, "kaisen.upload_describe", b, "path="+a.Path)
	return &response{status: 200, value: a.View()}, nil
}

// deleteUpload works in a suspended project and with the switches off, too: a file must be removable.
func (s *Server) deleteUpload(r *request) (*response, error) {
	id, e1 := r.id("build_id")
	upload, e2 := r.id("upload_id")
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	b, err := s.readableBuild(r, id)
	if err == nil {
		err = r.inKaisen(b)
	}
	if err != nil {
		return nil, err
	}
	var a *kaisen.Asset
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) (err error) {
		if a, err = s.buildUpload(ctx, tx, b, upload); err != nil {
			return err
		}
		if err := s.noRunNow(ctx, tx, b); err != nil {
			return err
		}
		return a.Delete(ctx, tx)
	}); err != nil {
		return nil, err
	}
	s.onBuildAudit(r, "kaisen.upload_delete", b, "path="+a.Path+" sha256="+a.Short())
	return &response{status: 204}, nil
}

func (s *Server) uploadContent(r *request) (*response, error) {
	b, id, err := s.buildPath(r, "upload_id")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	a, err := s.buildUpload(ctx, s.db, b, id)
	if err != nil {
		return nil, err
	}
	data, err := kaisen.AssetData(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	h, media, policy, shown := r.header, a.MIME, uploadPolicy, "inline"
	if a.MIME == "image/svg+xml" {
		policy = svgPolicy
	}
	if a.Kind == "reference" {
		media, policy, shown = "text/plain; charset=utf-8", uploadPolicy, "attachment"
	}
	h.Set("Content-Type", media)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	h.Set("ETag", `"`+a.SHA256+`"`)
	h.Set("Content-Security-Policy", policy)
	h.Set("Content-Disposition", shown+`; filename="`+a.Name()+`"`)
	return &response{status: 200, file: data}, nil
}

// --- administrators ---

func uploadSwitch(p *store.Project) *response {
	return &response{status: 200, value: pyjson.Obj{{K: "project_id", V: p.ID}, {K: "name", V: p.Name}, {K: "kaisen_uploads_enabled", V: p.Uploads}}}
}

func (s *Server) uploadProject(ctx context.Context, id int64) (*store.Project, error) {
	ps, err := store.Projects(ctx, s.db, "WHERE p.id = ? AND p.deleted_at IS NULL", id)
	if err == nil && len(ps) == 0 {
		return nil, fail(404, noProjectHere)
	}
	if err != nil {
		return nil, err
	}
	return ps[0], nil
}

func (s *Server) getUploadSwitch(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	p, err := s.uploadProject(r.Context(), id)
	if err != nil {
		return nil, err
	}
	return uploadSwitch(p), nil
}

func (s *Server) putUploadSwitch(r *request) (*response, error) {
	id, bad := r.id("project_id")
	m, err := pyval.Body(r.body, r.sent)
	var on bool
	if err == nil {
		on, _ = m.Bool("enabled", true, false)
		err = m.Done()
	}
	if err := pyval.Join(bad, err); err != nil {
		return nil, err
	}
	ctx := r.Context()
	p, err := s.uploadProject(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE projects SET kaisen_uploads_enabled = ? WHERE id = ?", on, id); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "kaisen.uploads_flag", "project", id, "project="+pyStr(id)+" enabled="+pyStr(on))
	p.Uploads = on
	return uploadSwitch(p), nil
}

var hashRx = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Server) findUploads(r *request) (*response, error) {
	q := pyval.Query(r.URL.RawQuery)
	hash, hashed := q.Str("sha256", pyval.Str{Nullable: true})
	build, inBuild := q.ID("build_id", false, true)
	most, ok := q.Int("limit", false, false, 1, 500)
	if !ok {
		most = 100
	}
	if err := q.Done(); err != nil {
		return nil, err
	}
	hash = strings.ToLower(pyval.Strip(hash))
	if hashed && !hashRx.MatchString(hash) {
		return nil, fail(422, "sha256 must be 64 hex characters.")
	}
	ctx := r.Context()
	all, err := kaisen.FindAssets(ctx, s.db, hash, build, inBuild, int(most))
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(all))
	for i, a := range all {
		b, err := kaisen.BuildByID(ctx, s.db, a.Build)
		if err != nil {
			return nil, err
		}
		var project, email any
		if b != nil {
			project = b.ProjectID
		}
		if a.CreatedBy.Valid {
			u, err := s.db.UserByID(ctx, a.CreatedBy.Int64)
			if err != nil {
				return nil, err
			}
			if u != nil {
				email = u.Email
			}
		}
		out[i] = append(a.View(), pyjson.Obj{{K: "orig_sha256", V: a.Received}, {K: "build_id", V: a.Build}, {K: "project_id", V: project}, {K: "build_deleted", V: b == nil || b.DeletedAt.Valid}, {K: "created_by_email", V: email}}...)
	}
	return &response{status: 200, value: out}, nil
}

func (s *Server) uploadTotals(r *request) (*response, error) {
	out, err := kaisen.UploadTotals(r.Context(), s.db)
	return &response{status: 200, value: out}, err
}

// takeDownUpload deletes a file for good: the same bytes are refused from now on, and no bundle holds them any more.
func (s *Server) takeDownUpload(r *request) (*response, error) {
	id, e1 := r.id("build_id")
	upload, e2 := r.id("upload_id")
	q := pyval.Query(r.URL.RawQuery)
	reason, _ := q.Str("reason", pyval.Str{Required: true, Min: 1, Max: 200})
	suspend, _ := q.Bool("suspend_app", false, false)
	if err := pyval.Join(e1, e2, q.Done()); err != nil {
		return nil, err
	}
	ctx := r.Context()
	reason = pyval.Strip(reason)
	b, err := kaisen.BuildByID(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	var app *store.App
	if b != nil { // the app may have left Kaisen, or outlived its build
		if app, err = b.LeftBehind(ctx, s.db); err != nil {
			return nil, err
		}
		if app != nil && app.DeletedAt.Valid { // it stops anyway
			app = nil
		}
	}
	var a *kaisen.Asset
	stopped := suspend && app != nil && app.Status != "suspended"
	if err := s.db.Tx(ctx, func(tx *store.Tx) error {
		if a, err = kaisen.AssetByID(ctx, tx, id, upload); err != nil {
			return err
		}
		if a == nil {
			return fail(404, noUpload)
		}
		if err := a.TakeDown(ctx, s.db, tx, r.user.ID, reason); err != nil || !stopped {
			return err
		}
		return s.db.SuspendApp(ctx, tx, app.ID, store.Stop{By: r.user.ID, Reason: "Upload taken down: " + reason}, "admin")
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "kaisen.upload_takedown", "kaisen_build", id, fmt.Sprintf("sha256=%s upload=%d app_suspended=%s reason=%s", a.Short(), upload, pyStr(stopped), reason))
	return &response{status: 200, value: pyjson.Obj{{K: "taken_down", V: true}, {K: "build_id", V: id}, {K: "sha256", V: a.SHA256}, {K: "app_suspended", V: stopped}, {K: "needs_redeploy", V: app != nil}}}, nil
}
