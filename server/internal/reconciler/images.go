package reconciler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Outcome says what a look at an app's image tag found.
type Outcome string

// Pinned: the app names a digest, so nothing can change. Filled: its first digest is noted. Updated: a new image is on its
// way. Rejected: the new image may not run here, so the old one stays. Unknown: the registry didn't say.
const (
	Pinned    Outcome = "pinned"
	Unchanged Outcome = "unchanged"
	Filled    Outcome = "filled"
	Updated   Outcome = "updated"
	Rejected  Outcome = "rejected"
	Unknown   Outcome = "error"
)

// WatchImages looks at the tag of every app that follows one.
func (r *Reconciler) WatchImages(ctx context.Context) error {
	ctx = r.set.Hold(ctx)
	apps, err := store.Apps(ctx, r.db, "status != 'suspended' AND auto_update = TRUE ORDER BY id")
	if err != nil {
		return err
	}
	for _, a := range apps {
		if a, err = store.FindApp(ctx, r.db, "id = ? AND status != 'suspended'", a.ID); err == nil && a != nil { // the round takes a while
			_, err = r.Refresh(ctx, a, nil)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			slog.Error("following an image failed", "err", err)
		}
	}
	return nil
}

func short(digest string) string { return store.Cut(strings.TrimPrefix(digest, "sha256:"), 12) }

// Refresh looks at an app's image tag now. by is who asked, or nil.
func (r *Reconciler) Refresh(ctx context.Context, a *store.App, by *store.User) (Outcome, error) {
	tag, was := registry.Tag(a.Image), a.Digest.String
	if tag == "" {
		return Pinned, nil
	}
	login, err := r.LoginFor(ctx, a.ID, a.Image)
	if err != nil && !errors.Is(err, ErrUnreadable) {
		return Unknown, err
	}
	digest := ""
	if err == nil {
		digest, err = r.Images.Digest(ctx, a.Image, login)
	}
	if login != nil && errors.Is(err, registry.ErrNoImage) || errors.Is(err, ErrUnreadable) {
		return r.noAccess(ctx, a)
	}
	if err != nil {
		slog.Warn("looking up an image failed", "app", a.ID, "err", err)
		return Unknown, nil
	}
	if digest == was || digest == a.Rejected.String { // a rejected one isn't tried again
		if digest == was {
			a.UpdateError = sql.NullString{}
		}
		_, err := store.ImageSeen(ctx, r.db, a, was, false)
		return Unchanged, err
	}
	info, err := r.Images.Inspect(ctx, a.Image, login)
	if err != nil {
		slog.Warn("reading an image failed", "app", a.ID, "err", err)
		return Unknown, nil
	}
	most := r.limits.Effective(ctx, a).ImageMB * mib
	uid, refused := registry.Check(info, most)
	if refused != nil {
		why := fmt.Sprintf("New image for :%s is %d MB, over the %d MB limit; still running the previous version.", tag, (info.Size-1)/mib+1, most/mib)
		if _, err := registry.Check(info, math.MaxInt64); err != nil {
			why = fmt.Sprintf("New image for :%s runs as root, which isn't allowed; still running the previous version.", tag)
		}
		if why = store.Cut(why, 255); a.UpdateError.String != why {
			a.UpdateError, a.UpdateErrorDismissed = text(why), false
		}
		_, err := store.ImageSeen(ctx, r.db, a, was, false)
		return Rejected, err
	}
	if info.Digest != "" {
		digest = info.Digest
	}
	a.Digest, a.Rejected, a.RunAs, a.UpdateError = text(digest), sql.NullString{}, uid, sql.NullString{}
	ok := false
	if err := r.db.Tx(ctx, func(tx *store.Tx) error { ok, err = store.ImageSeen(ctx, tx, a, was, was != ""); return err }); err != nil {
		return Unknown, err
	}
	switch {
	case !ok: // its owner changed the image meanwhile, and that was checked too
		return Unchanged, nil
	case was == "":
		return Filled, nil // the next sweep pins it
	}
	r.db.Audit(ctx, by, "system", "app.image_updated", "app", a.ID, fmt.Sprintf(":%s %s -> %s", tag, short(was), short(digest)))
	return Updated, nil
}

// noAccess tells an app's owner that the saved login can't read the image any more: nothing else shows it until the app has
// to move to another node.
func (r *Reconciler) noAccess(ctx context.Context, a *store.App) (Outcome, error) {
	was, why := a.Digest.String, store.Cut(fmt.Sprintf("The login saved for %s can't read this image any more; still running the previous version. Save a new token in the app's settings.", registry.Host(a.Image)), 255)
	if a.UpdateError.String != why {
		a.UpdateError, a.UpdateErrorDismissed = text(why), false
	}
	_, err := store.ImageSeen(ctx, r.db, a, was, false)
	return Rejected, err
}
