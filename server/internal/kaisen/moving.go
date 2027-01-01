package kaisen

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Moving a build out of Kaisen, and back (docs/design/kaisen-moving-out.md). A build that has moved out is read-only, and its app is
// an ordinary one with the same address, database, bucket, volume, secrets and code. The build keeps app_id, and the app loses
// kaisen_build_id.

// Moved is the status of such a build.
const Moved = "moved"

const (
	// ReadOnly answers whoever tries to change one.
	ReadOnly = "This build has moved out of Kaisen, so it can't be changed here. You can fork it, or return it to Kaisen."

	soMoved  = " So the build has moved out of Kaisen."
	ownImage = "The app has its own image now. Fork this build to go on with Kaisen's version."
)

// OnRuntime reports whether an image is Kaisen's own, of any version: the app's code is then the bundle that Kaisen made.
func OnRuntime(cfg *config.Config, image string) bool {
	return cfg.KaisenRuntime != "" && registry.Repository(image) == registry.Repository(cfg.KaisenRuntime)
}

// LeftBehind is the app that a build had, if it still exists, or nil.
func (b *Build) LeftBehind(ctx context.Context, q store.Q) (*store.App, error) {
	return store.FindApp(ctx, q, "id = ?", b.AppID)
}

// MoveOut reports false if the build has moved already. why says that somebody changed the code outside Kaisen, which the app's
// channels hear about. While a run is going it returns a Refusal.
func MoveOut(ctx context.Context, db *store.DB, build, project int64, why string) (moved bool, err error) {
	err = db.LockProjects(ctx, []int64{project}, func(tx *store.Tx) error {
		b, err := BuildByID(ctx, tx, build)
		if err != nil || b == nil || b.DeletedAt.Valid || b.Status == Moved {
			return err
		}
		if last, err := LatestRun(ctx, tx, build, false); err != nil {
			return err
		} else if last.Active() {
			return refusal("Kaisen is working on this build. Stop the run first, or wait until it's done.")
		}
		app, err := b.App(ctx, tx)
		if err != nil {
			return err
		}
		if app != nil {
			if _, err := tx.ExecContext(ctx, "UPDATE apps SET kaisen_build_id = NULL WHERE id = ?", app.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE app_jobs SET source = 'user' WHERE app_id = ? AND source = 'kaisen'", app.ID); err != nil {
				return err
			}
			if why != "" {
				if err := db.Notify(ctx, tx, app.ID, "moved_out", why+" It still runs Kaisen's last version."); err != nil {
					return err
				}
			}
		}
		moved = true
		return mirror(ctx, tx, build, Moved)
	})
	return moved && err == nil, err
}

// stuck says why a build can't return, or "".
func (b *Build) stuck(ctx context.Context, q store.Q, cfg *config.Config, app *store.App) (string, error) {
	if app == nil {
		return "", nil
	}
	if app.ProjectID.Int64 != b.ProjectID {
		return "The app is in another project now. Fork this build to go on with Kaisen's version.", nil
	}
	ran, err := store.List(ctx, q, func(s *string) []any { return []any{s} }, "SELECT image_ref FROM app_image_history WHERE app_id = ?", app.ID)
	for _, image := range append(ran, &app.Image) {
		if !OnRuntime(cfg, *image) {
			return ownImage, err
		}
	}
	return "", err
}

// ComeBack takes a build back into Kaisen, which goes on from its own copy. branch is where it pushes from now on, if the old one
// has somebody else's changes.
func ComeBack(ctx context.Context, db *store.DB, cfg *config.Config, build, project int64, branch string) error {
	return db.LockProjects(ctx, []int64{project}, func(tx *store.Tx) error {
		b, err := BuildByID(ctx, tx, build)
		if err != nil {
			return err
		}
		if b == nil || b.Status != Moved {
			return refusal("This build is in Kaisen already.")
		}
		app, err := b.LeftBehind(ctx, tx)
		if err != nil {
			return err
		}
		if why, err := b.stuck(ctx, tx, cfg, app); err != nil {
			return err
		} else if why != "" {
			return refusal(why)
		}
		last, err := LatestRun(ctx, tx, build, false)
		if err != nil {
			return err
		}
		status := "idle"
		if last != nil {
			status = last.Status
		}
		if err := mirror(ctx, tx, build, status); err != nil {
			return err
		}
		if branch != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE kaisen_builds SET github_branch = ? WHERE id = ?", branch, build); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE kaisen_pushes SET error_code = NULL WHERE build_id = ? AND error_code = ?", build, EditedOutside); err != nil { // settled
			return err
		}
		if app == nil {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE apps SET kaisen_build_id = ? WHERE id = ?", build, app.ID); err != nil {
			return err
		}
		files, err := Files(ctx, tx, build)
		if err != nil {
			return err
		}
		want, err := Want(files, cfg)
		var no *DeployError
		if errors.As(err, &no) { // the next deployment says what is wrong with kaisen.json
			return nil
		} else if err != nil {
			return err
		}
		for _, j := range want.Jobs {
			if _, err := tx.ExecContext(ctx, "UPDATE app_jobs SET source = 'kaisen' WHERE app_id = ? AND name = ?", app.ID, j.Name); err != nil {
				return err
			}
		}
		return nil
	})
}

// --- changes made outside Kaisen ---

const checkPatience = 15 * time.Second // a person waits for the run to start

// outside asks GitHub whether the next push would undo changes. When GitHub can't tell it's nil: the push looks again.
func outside(ctx context.Context, db *store.DB, hub GitHub, b *Build, token string) (*GitHubError, Commit, error) {
	if b.Output.Mode != "github" || b.Output.Repo == "" || token == "" {
		return nil, Commit{}, nil
	}
	c, err := b.commit(ctx, db)
	if err != nil || !c.Known {
		return nil, c, err
	}
	ctx, cancel := context.WithTimeout(ctx, checkPatience)
	defer cancel()
	var no *GitHubError
	switch err := hub.CheckOutside(ctx, token, c); {
	case err == nil:
	case !errors.As(err, &no):
		slog.Error("kaisen outside check failed", "build", b.ID, "err", err)
	case no.Code == EditedOutside:
		return no, c, nil
	}
	return nil, c, nil
}

// Edited says why no run may start: the code was changed outside Kaisen since its last push, so the build has just moved out.
func Edited(ctx context.Context, db *store.DB, hub GitHub, b *Build, token string, user int64) (string, error) {
	no, _, err := outside(ctx, db, hub, b, token)
	if err != nil || no == nil {
		return "", err
	}
	return noticed(ctx, db, b, sql.NullInt64{Int64: user, Valid: true}, no)
}

// BranchToReturnTo is a new branch, if the one that the build pushed to has changes from outside, or "".
func BranchToReturnTo(ctx context.Context, db *store.DB, hub GitHub, b *Build, token string) (string, error) {
	no, c, err := outside(ctx, db, hub, b, token)
	if err != nil || no == nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, checkPatience)
	defer cancel()
	return hub.FreeBranch(ctx, token, c)
}

// noticed records as a push that failed that the code was changed outside Kaisen, for the page, and moves the build out. It returns what
// to tell people.
func noticed(ctx context.Context, db *store.DB, b *Build, user sql.NullInt64, no *GitHubError) (string, error) {
	now := time.Now().UTC()
	last, err := LatestPush(ctx, db, b.ID, now)
	if err != nil {
		return "", err
	}
	text := no.Text
	moved, err := MoveOut(ctx, db, b.ID, b.ProjectID, text)
	var busy Refusal
	switch {
	case errors.As(err, &busy): // somebody pressed Push during a run: the check after it, or the next one, moves the build
	case err != nil:
		return "", err
	default:
		text += soMoved
	}
	if moved {
		db.Audit(ctx, nil, "", "kaisen.move_out", "kaisen_build", b.ID, "changed outside: "+no.URL)
	}
	if last != nil && last.Status == "running" {
		return text, nil // that push ends with it
	}
	_, err = db.Insert(ctx, db, "INSERT INTO kaisen_pushes (build_id, started_by, status, message, error_code, url, created_at, finished_at) VALUES (?, ?, 'error', ?, ?, ?, ?, ?)",
		b.ID, user, text, no.Code, no.URL, store.At(now), store.At(now))
	return text, err
}

// --- what people see ---

func filled(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type exit struct{ reason, message, url, stuck any }

func (b *Build) exit(ctx context.Context, q store.Q, cfg *config.Config, app *store.App) (e exit, err error) {
	e.reason = "by_hand"
	p, err := LatestPush(ctx, q, b.ID, time.Now())
	if err != nil {
		return e, err
	}
	if p != nil && p.Code.String == EditedOutside {
		e.reason, e.message, e.url = "edited", filled(p.Message.String), filled(p.URL.String)
	}
	why, err := b.stuck(ctx, q, cfg, app)
	e.stuck = filled(why)
	return e, err
}

// ExitView is what the page of a build that has moved out shows, or nil.
func (b *Build) ExitView(ctx context.Context, q store.Q, cfg *config.Config) (any, error) {
	if b.Status != Moved {
		return nil, nil
	}
	app, err := b.LeftBehind(ctx, q)
	if err != nil {
		return nil, err
	}
	e, err := b.exit(ctx, q, cfg, app)
	var id, name any
	if app != nil {
		id, name = app.ID, app.Name
	}
	return pyjson.Obj{{K: "reason", V: e.reason}, {K: "message", V: e.message}, {K: "url", V: e.url}, {K: "app_id", V: id}, {K: "app_name", V: name}, {K: "stuck", V: e.stuck}}, err
}

// AppExitView is the same for the app's page, with what somebody needs to build an image of their own. It's nil for other apps.
func AppExitView(ctx context.Context, q store.Q, cfg *config.Config, app *store.App) (any, error) {
	if app.BuildID.Int64 != 0 {
		return nil, nil
	}
	b, err := one(store.List(ctx, q, (*Build).fields, "SELECT "+buildCols+" FROM kaisen_builds WHERE app_id = ? ORDER BY id DESC LIMIT 1", app.ID))
	if err != nil || b == nil {
		return nil, err
	}
	var e exit
	var id, name, repo, branch, health, dockerfile any
	ours := b.ProjectID == app.ProjectID.Int64 // people of another project that has the app now don't learn about the build
	if ours {
		name, repo, branch = b.Name, filled(b.Output.Repo), (&Commit{Slug: b.Slug, Branch: b.Output.Branch}).target()
	}
	if ours && !b.DeletedAt.Valid {
		if b.Status == Moved {
			if e, err = b.exit(ctx, q, cfg, app); err != nil {
				return nil, err
			}
		}
		files, err := Files(ctx, q, b.ID)
		if err != nil {
			return nil, err
		}
		m, _ := manifest(files["kaisen.json"])
		_, has := files["Dockerfile"]
		id, health, dockerfile = b.ID, healthPath(m), has
	}
	return pyjson.Obj{{K: "build_id", V: id}, {K: "build_name", V: name}, {K: "on_runtime", V: OnRuntime(cfg, app.Image)}, {K: "reason", V: e.reason}, {K: "message", V: e.message},
		{K: "url", V: e.url}, {K: "stuck", V: e.stuck}, {K: "repo", V: repo}, {K: "branch", V: branch}, {K: "health_path", V: health}, {K: "dockerfile", V: dockerfile}}, nil
}

// LeaveRuntime is for an app that gets an image of its own: what only Kaisen's image uses goes. The bundle's address stays, for a
// rollback.
func LeaveRuntime(ctx context.Context, tx *store.Tx, app int64) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM app_env_vars WHERE app_id = ? AND `key` IN (?, ?, ?)", app, TestSecret, browserVar, "KAISEN_BROWSER_ERRORS")
	return err
}
