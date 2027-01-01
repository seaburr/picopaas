package reconciler

import (
	"context"

	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/store"
)

// login picks the login that pulls an image, or nil. Each one is for its own registry and no other. Kaisen's image is public,
// so a login that stopped working can't get in its way.
func (r *Reconciler) login(ref string, all []*store.RegistryLogin) (*registry.Login, error) {
	l := store.LoginFor(all, registry.Host(ref))
	if l == nil || r.cfg.KaisenRuntime != "" && registry.Repository(ref) == registry.Repository(r.cfg.KaisenRuntime) {
		return nil, nil
	}
	token, err := r.box.Decrypt(l.Token)
	if err != nil {
		return nil, ErrUnreadable
	}
	return &registry.Login{User: l.User, Token: token}, nil
}

// LoginFor is the login that an app pulls an image with, or nil.
func (r *Reconciler) LoginFor(ctx context.Context, app int64, ref string) (*registry.Login, error) {
	all, err := store.RegistryLogins(ctx, r.db, "app_id = ?", app)
	if err != nil {
		return nil, err
	}
	return r.login(ref, all)
}
