package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/spec"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Deploying a build: its files become a bundle, and an app that runs the preview image fetches it. The app goes the way of
// every other spec, in the name of the person who created the build.

const deployTries = 3

// errMoved says that the build's app isn't the one that was locked.
var errMoved = errors.New("the build's app has changed")

// deployBuild brings the build's app up to date, or makes it. Unless force is set, an app that is up to date stays as it is,
// and changed is false. What is wrong with the build comes back as a *kaisen.DeployError.
func (s *Server) deployBuild(ctx context.Context, b *kaisen.Build, force bool) (app int64, changed bool, err error) {
	ctx = s.set.Hold(ctx)
	for range deployTries {
		if app, changed, err = s.tryDeploy(ctx, b, force); !errors.Is(err, errMoved) {
			break
		}
	}
	var no *Error
	switch {
	case errors.Is(err, errMoved) || store.IsIntegrity(err):
		err = &kaisen.DeployError{Text: "Another deployment of this build is running. Try again.", Status: 409}
	case errors.As(err, &no):
		err = &kaisen.DeployError{Text: no.Detail, Final: no.Status == 403 || no.Status == 404, Status: no.Status}
	}
	return app, changed, err
}

func (s *Server) tryDeploy(ctx context.Context, b *kaisen.Build, force bool) (app int64, changed bool, err error) {
	never := func(status int, text string) (int64, bool, error) {
		return 0, false, &kaisen.DeployError{Text: text, Final: true, Status: status}
	}
	if s.cfg.KaisenRuntime == "" {
		return never(409, "Previews are not available yet: the platform has no Kaisen runtime image configured. Ask an administrator.")
	}
	creator, err := s.db.UserByID(ctx, b.CreatedBy)
	if err != nil {
		return 0, false, err
	}
	if creator == nil || creator.Status != "active" {
		return never(422, "The person who created this build can no longer deploy (account not active).")
	}
	// What has to be known before the locks: which app that is, and what its image is like. A registry can take its time.
	files, err := kaisen.Files(ctx, s.db, b.ID)
	if err != nil {
		return 0, false, err
	}
	was, err := s.previewApp(ctx, s.db, b)
	if err != nil {
		return 0, false, err
	}
	early, _ := kaisen.Want(files, s.cfg)
	volume := early != nil && early.Volume != ""
	img, noImage := s.checkImage(ctx, s.cfg.KaisenRuntime, was)

	created := was.ID == 0
	var name string
	err = s.db.Locked(ctx, store.Locks{Platform: volume, Projects: []int64{b.ProjectID}, App: was.ID}, func(tx *store.Tx) error {
		now, err := kaisen.BuildByID(ctx, tx, b.ID)
		if err != nil {
			return err
		}
		if now == nil || now.DeletedAt.Valid {
			return &kaisen.DeployError{Text: "This build was deleted.", Final: true, Status: 404}
		}
		*b = *now
		project, err := store.LiveProject(ctx, tx, b.ProjectID)
		if err != nil {
			return err
		}
		if project == nil {
			return &kaisen.DeployError{Text: "The project this build belongs to was deleted.", Final: true, Status: 422}
		}
		if project.Status == "suspended" {
			return &kaisen.DeployError{Text: "This project was suspended by an administrator, so nothing can be deployed.", Final: true, Status: 403}
		}
		p := &kaisen.Preview{Build: b}
		if p.App, err = s.previewApp(ctx, tx, b); err != nil {
			return err
		}
		if p.App.ID != was.ID {
			return errMoved
		}
		notes, err := kaisen.Refresh(ctx, s.db, tx, b.ID)
		if err != nil {
			return err
		}
		if files, err = kaisen.Files(ctx, tx, b.ID); err != nil {
			return err
		}
		if name = p.App.Name; created {
			name = b.Name
			clash, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM apps WHERE project_id = ? AND name = ? AND deleted_at IS NULL", project.ID, name)
			if err != nil {
				return err
			}
			if clash > 0 {
				return &kaisen.DeployError{Text: "This project already has an app named " + name + ". Rename the build and deploy again.", Final: true, Status: 409}
			}
		} else if p.Env, err = envOf(ctx, tx, p.App.ID); err != nil {
			return err
		}
		if p.Want, err = kaisen.Want(files, s.cfg); err != nil {
			return err
		}
		if p.Want.Volume != "" && !volume {
			return errMoved
		}
		if err := p.Read(ctx, s.db, tx, s.secrets, files, project); err != nil {
			return err
		}
		hasServer := func(engine string) (bool, error) {
			n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM db_servers WHERE engine = ?", engine)
			return n > 0, err
		}
		if err := p.Check(s.set.Bool(ctx, "kaisen_web_blocked_with_app_credentials"), hasServer); err != nil {
			return err
		}
		if !created {
			if err := kaisen.CheckJobs(ctx, tx, p.App.ID, p.Want.Jobs, s.cfg.JobsMax); err != nil {
				return err
			}
		}
		token, hash, err := kaisen.MakeBundle(ctx, s.db, tx, b, files, !created && !force && !p.Stale(s.secrets))
		if err != nil {
			return err
		}
		if changed = token != ""; changed {
			text, secrets := p.Spec(name, s.cfg.KaisenRuntime, project.Slug, s.cfg.PublicURL+"/kaisen/bundles/"+token+".tar.gz", hash, s.secrets)
			if err := s.deployPreview(ctx, tx, p.App, project, creator, text, secrets, img, noImage); err != nil {
				return err
			}
			if err := p.Deployed(ctx, s.db, tx, files, notes); err != nil {
				return err
			}
		}
		app, b.AppID = p.App.ID, sql.NullInt64{Int64: p.App.ID, Valid: true}
		if err := s.db.DeclareJobs(ctx, tx, app, p.Want.Jobs); err != nil {
			return err
		}
		return kaisen.CloseNotices(ctx, tx, b.ID)
	})
	if err != nil || !changed {
		return app, false, err
	}
	action, isNew := "app.update", "False"
	if created {
		action, isNew = "app.create", "True"
	}
	s.db.Audit(ctx, creator, "", action, "app", app, "name="+name+" via=spec")
	s.db.Audit(ctx, creator, "", "kaisen.deploy", "kaisen_build", b.ID, fmt.Sprintf("app=%d created=%s", app, isNew))
	return app, true, nil
}

// previewApp is the app of a build, or an empty one. An app that was moved to another project isn't the build's any more.
func (s *Server) previewApp(ctx context.Context, q store.Q, b *kaisen.Build) (*store.App, error) {
	a, err := store.FindApp(ctx, q, "id = ? AND kaisen_build_id = ? AND project_id = ?", b.AppID, b.ID, b.ProjectID)
	if err != nil {
		return nil, err
	}
	if a == nil { // its name may be there without the build knowing
		a, err = store.FindApp(ctx, q, "project_id = ? AND name = ? AND kaisen_build_id = ?", b.ProjectID, b.Name, b.ID)
	}
	if a == nil {
		a = &store.App{}
	}
	return a, err
}

// deployPreview does what deploySpec does, for a caller that holds the locks. a gets the id of a new app.
func (s *Server) deployPreview(ctx context.Context, tx *store.Tx, a *store.App, p *store.Project, creator *store.User, text string, secrets map[string]string, img *image, noImage error) error {
	sp, err := spec.Parse(text, settings.Max("override_volume_max_gi"))
	if err != nil {
		return fail(422, err.Error())
	}
	m, err := store.MembershipOf(ctx, tx, p.ID, creator.ID)
	if err != nil {
		return err
	}
	if m == nil {
		return fail(404, "We can't find a project with the slug "+p.Slug+". Check `picopaas projects`.")
	}
	if a.Status == "suspended" {
		return fail(403, appSuspended)
	}
	env, err := specEnv(sp, secrets)
	if err != nil {
		return err
	}
	if a.ID == 0 {
		if err := s.checkRoom(ctx, tx, p); err != nil {
			return err
		}
	}
	if noImage != nil {
		return noImage
	}
	if err := checkEnv(env, sp.DB, sp.Storage); err != nil {
		return err
	}
	c := &specChange{spec: sp, secrets: secrets, env: env, image: img}
	if a.ID == 0 {
		d := c.draft()
		err := s.add(ctx, tx, p.ID, creator.ID, d)
		a.ID = d.ID
		return err
	}
	restart, err := s.applySpec(ctx, tx, a, c)
	if err != nil {
		return err
	}
	return store.SaveApp(ctx, tx, a, restart)
}

func (s *Server) startDeploy(r *request, b ownBuild) (*response, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	_, _, err := s.deployBuild(ctx, b.Build, true)
	var no *kaisen.DeployError
	if errors.As(err, &no) {
		return nil, fail(no.Status, no.Text)
	}
	if err != nil {
		return nil, err
	}
	// a record to read, not a notice to act on: without it the page would show how the deployment before this one went
	if err := kaisen.Tell(ctx, s.db, s.db, b.ID, sql.NullInt64{}, "deploy", "Deployment started from the build page. Follow it on App health.", "closed"); err != nil {
		return nil, err
	}
	out, err := s.buildOut(r, b.ID)
	return &response{status: 200, value: out}, err
}
