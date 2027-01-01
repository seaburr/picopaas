package reconciler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/objectstore"
	"github.com/seaburr/picopaas/server/internal/store"
)

// An app with more data in its database than its limit can only read it until there is less, and the same goes for its
// bucket. While it is over the limit this is enforced at every check: the app may have opened new sessions since.

const mib = 1 << 20

var errNoStore = errors.New("the platform has no object store")

// CheckDatabases measures every app's database and enforces the limits.
func (r *Reconciler) CheckDatabases(ctx context.Context) error {
	all, err := store.Databases(ctx, r.db, "TRUE")
	if err != nil {
		return err
	}
	return check(r.set.Hold(ctx), r, all, func(d *store.Database) int64 { return d.AppID }, r.checkDatabase)
}

// CheckBuckets measures every app's bucket and enforces the limits.
func (r *Reconciler) CheckBuckets(ctx context.Context) error {
	all, err := store.Buckets(ctx, r.db, "TRUE")
	if err != nil {
		return err
	}
	return check(r.set.Hold(ctx), r, all, func(b *store.Bucket) int64 { return b.AppID }, r.checkBucket)
}

// CheckApp checks one app now, because its limits were changed.
func (r *Reconciler) CheckApp(ctx context.Context, id int64) error {
	ctx = r.set.Hold(ctx)
	dbs, err := store.Databases(ctx, r.db, "d.app_id = ?", id)
	buckets, err2 := store.Buckets(ctx, r.db, "app_id = ?", id)
	return errors.Join(err, err2, check(ctx, r, dbs, func(d *store.Database) int64 { return d.AppID }, r.checkDatabase),
		check(ctx, r, buckets, func(b *store.Bucket) int64 { return b.AppID }, r.checkBucket))
}

// check runs f for each item and its app. One that fails is logged; the next check tries it again.
func check[T any](ctx context.Context, r *Reconciler, all []*T, app func(*T) int64, f func(context.Context, *store.App, *T) error) error {
	for _, x := range all {
		as, err := store.AnyApps(ctx, r.db, "id = ? AND status != 'deleted'", app(x))
		if err == nil && len(as) == 1 {
			err = f(ctx, as[0], x)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			slog.Warn("checking a data limit failed", "app", app(x), "err", err)
		}
	}
	return nil
}

// DatabaseSize measures an app's database.
func (r *Reconciler) DatabaseSize(ctx context.Context, d *store.Database) (int64, error) {
	admin, err := r.server(&d.Server)
	if err != nil {
		return 0, err
	}
	return admin.Size(ctx, d.AppID)
}

func (r *Reconciler) checkDatabase(ctx context.Context, a *store.App, d *store.Database) error {
	admin, err := r.server(&d.Server)
	if err != nil {
		return err
	}
	size, err := admin.Size(ctx, a.ID)
	if err != nil {
		return err
	}
	limit := r.limits.Effective(ctx, a).DBQuotaMB * mib
	over, restart := size > limit, ""
	switch {
	case over:
		password, err := r.box.Decrypt(d.Token)
		if err != nil {
			password = "" // the administrator ends the sessions then
		}
		// PostgreSQL can't take the right to write away from an owner, so far over the limit the app loses its access.
		locked := d.Server.Engine == "pg" && float64(size) > float64(limit)*r.cfg.Work.PGHardRatio
		ended, err := admin.Freeze(ctx, a.ID, password, locked)
		if err != nil {
			return err
		}
		if !d.Over || ended.Killed+ended.Failed > 0 {
			slog.Warn("a database is over its limit", "app", a.ID, "bytes", size, "limit", limit, "sessions_ended", ended.Killed, "failed", ended.Failed, "by", ended.Path)
		}
		if !d.Over && !ended.Sure() { // restarting the app closes whatever is still open
			slog.Warn("restarting an app because its database sessions may still be open", "app", a.ID)
			restart = Nonce()
		}
	case d.Over:
		if err := admin.Unfreeze(ctx, a.ID); err != nil {
			return err
		}
		slog.Warn("a database is below its limit again", "app", a.ID, "bytes", size, "limit", limit)
	}
	return r.db.DatabaseMeasured(context.WithoutCancel(ctx), d, size, over, restart)
}

// Nonce is a value that an app has not had, so that it gets new pods.
func Nonce() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // doesn't fail
	return hex.EncodeToString(b)
}

func (r *Reconciler) checkBucket(ctx context.Context, a *store.App, b *store.Bucket) error {
	if r.Objects == nil {
		return errNoStore
	}
	size, err := r.Objects.Size(ctx, a.ID)
	if err != nil {
		return err
	}
	return r.BucketIs(ctx, a, b, size)
}

// BucketIs stores the size of an app's bucket and stops or allows writes when it crossed the limit.
func (r *Reconciler) BucketIs(ctx context.Context, a *store.App, b *store.Bucket, size int64) error {
	limit := r.limits.Effective(ctx, a).StorageQuotaMB * mib
	over := size > limit
	var c *objectstore.Creds
	if over != b.Over {
		slog.Warn("a bucket crossed its limit", "app", a.ID, "bytes", size, "limit", limit, "read_only", over)
		var err error
		if c, err = r.Objects.SetReadOnly(ctx, a.ID, over); err != nil {
			return err
		}
	}
	ctx = context.WithoutCancel(ctx)
	if c == nil {
		if err := r.db.BucketMeasured(ctx, b, size, over, nil); err != nil {
			return err
		}
		return r.Objects.RevokeOthers(ctx, a.ID, b.KeyID, r.keyWait(a.Status))
	}
	return r.keep(ctx, a.ID, c, func(key *store.Bucket) error { return r.db.BucketMeasured(ctx, b, size, over, key) })
}

// keyWait is how old an app's new key has to be before the others are revoked. Without the old one, pods that wait to be
// replaced lose their files, for good if the new ones can't start (K259), and with it they can go on writing over the limit.
// So they keep it, but never longer than a deploy may take. The age of the new key counts, which another deploy can't reset.
// The check after this one would be too late, so it's one interval less, and a little more for checks that vary.
func (r *Reconciler) keyWait(status string) time.Duration {
	switch status {
	case "pending", "deploying", "error":
		return max(0, deployTimeout-r.cfg.Work.StorageQuotaEvery+30*time.Second)
	}
	return 0
}

// keep stores a new key with save. If that fails the app goes on with the old one, and the new one is deleted.
func (r *Reconciler) keep(ctx context.Context, app int64, c *objectstore.Creds, save func(*store.Bucket) error) error {
	token, err := r.box.Encrypt(c.Secret)
	if err == nil {
		err = save(&store.Bucket{AppID: app, KeyID: c.KeyID, Token: token})
	}
	if err != nil {
		if e := r.Objects.DeleteKey(ctx, c.KeyID); e != nil {
			slog.Warn("a new key could be neither stored nor deleted", "app", app, "err", e)
		}
	}
	return err
}

// RotateDatabase gives an app's database another password. The new one is stored first: should the server refuse it, the old
// one is put back, and should that fail as well, the next rotation repairs it.
func (r *Reconciler) RotateDatabase(ctx context.Context, d *store.Database) error {
	ctx = context.WithoutCancel(ctx)
	admin, err := r.server(&d.Server)
	if err != nil {
		return err
	}
	password := dbadmin.NewPassword()
	token, err := r.box.Encrypt(password)
	if err != nil {
		return err
	}
	if ok, err := store.SetPassword(ctx, r.db, d.AppID, token, d.Token); err != nil || !ok {
		return errors.Join(err, errors.New("the password was changed at the same time"))
	}
	if err := admin.SetPassword(ctx, d.AppID, password); err != nil {
		_, back := store.SetPassword(ctx, r.db, d.AppID, d.Token, token)
		return errors.Join(err, back)
	}
	if err := store.RequeueApp(ctx, r.db, d.AppID); err != nil { // the next sweep sees that the app has the old password
		slog.Warn("an app with a new database password could not be queued", "app", d.AppID, "err", err)
	}
	return nil
}

// RotateBucket gives an app's bucket another key and revokes the old one.
func (r *Reconciler) RotateBucket(ctx context.Context, b *store.Bucket) error {
	if r.Objects == nil {
		return errNoStore
	}
	ctx = context.WithoutCancel(ctx)
	c, err := r.Objects.Rotate(ctx, b.AppID, b.KeyID)
	if err != nil {
		return err
	}
	if err := r.keep(ctx, b.AppID, c, func(key *store.Bucket) error { return r.db.NewKey(ctx, key, b.KeyID) }); err != nil {
		return err
	}
	if err := r.Objects.RevokeOthers(ctx, b.AppID, c.KeyID, 0); err != nil {
		slog.Warn("the old key could not be revoked; the next check tries again", "app", b.AppID, "err", err)
	}
	return nil
}
