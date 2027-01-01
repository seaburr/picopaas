package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"unicode"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Logins for images that aren't public (docs/design/private-images.md). Each belongs to one app and one registry, is checked by
// reading the app's image with it, and never leaves again except to that registry and to the app's nodes.

const (
	loginUserMax, loginTokenMax = 255, 4096

	notFoundOrPrivate = "Couldn't find that image, or it's private. Check the name and tag. If it's private, add a login for its registry."
	changedMeanwhile  = "This app was changed meanwhile. Try again in a moment."
	registryDown      = "Couldn't reach the registry to check the image. Try again in a moment."
)

// readLogin reads the login that comes with an image, or returns nil.
func readLogin(m *pyval.Model) *registry.Login {
	var l registry.Login
	if !m.Sub("registry_login", true, func(m *pyval.Model) { l = loginFields(m) }) {
		return nil
	}
	return &l
}

func loginFields(m *pyval.Model) (l registry.Login) {
	user, ok := m.Str("username", pyval.Str{Required: true, Min: 1, Max: loginUserMax})
	if l.User = strings.TrimSpace(user); ok && (l.User == "" || strings.Contains(l.User, ":") || strings.ContainsFunc(l.User, unicode.IsControl)) {
		m.Refuse("username", "Enter the user name for the registry, without a colon.")
	}
	token, ok := m.Str("token", pyval.Str{Required: true, Min: 1, Max: loginTokenMax})
	if l.Token = strings.TrimSpace(token); ok && (l.Token == "" || strings.Contains(l.Token, "\x00")) {
		m.Refuse("token", "Enter an access token for the registry.")
	}
	return l
}

func (s *Server) loginRate(ctx context.Context, r *request, l *registry.Login) error {
	if l == nil {
		return nil
	}
	return s.limit.CheckRegistryLogin(ctx, r.user.ID)
}

// readImage reads what the registry says about an image, with the login of the request or else the one that the app has. It
// returns the first kind, encrypted, for the caller to save.
func (s *Server) readImage(ctx context.Context, ref string, a *store.App, sent *registry.Login) (registry.Info, *store.RegistryLogin, error) {
	login, err := sent, error(nil)
	if sent == nil && a.ID != 0 {
		if login, err = s.work.LoginFor(ctx, a.ID, ref); err != nil && !errors.Is(err, reconciler.ErrUnreadable) {
			return registry.Info{}, nil, err
		} else if err != nil {
			slog.Error("a registry login can't be decrypted", "app", a.ID)
			return registry.Info{}, nil, fail(422, "The login saved for "+registry.Host(ref)+" can't be read any more. Save it again.")
		}
	}
	info, err := s.work.Images.Inspect(ctx, ref, login)
	if err != nil { // the reason goes to the log only: it would help someone who probes the network through us
		slog.Warn("an image can't be used", "image", ref, "login", login != nil, "err", err)
		if login != nil && errors.Is(err, registry.ErrNoImage) {
			return info, nil, fail(422, "Couldn't read that image with the login for "+registry.Host(ref)+". Check the name and tag, the user name, and that the token may read this image.")
		}
		return info, nil, fail(422, notFoundOrPrivate)
	}
	if sent == nil {
		return info, nil, nil
	}
	token, err := s.secrets.Encrypt(sent.Token)
	return info, &store.RegistryLogin{Host: registry.Host(ref), User: sent.User, Token: token}, err
}

// keepLogin saves a login that was checked, and reports whether the app has to be deployed for it: its pods name the secret
// with the login from the first one on, and a pod that couldn't pull its image has to try again.
func (s *Server) keepLogin(ctx context.Context, tx *store.Tx, a *store.App, l *store.RegistryLogin) (restart bool, err error) {
	old, err := store.RegistryLogins(ctx, tx, "app_id = ? AND host = ?", a.ID, l.Host)
	if err != nil {
		return false, err
	}
	l.AppID, a.UpdateError = a.ID, sql.NullString{} // perhaps it said that the old token stopped working
	return len(old) == 0 || a.Status == "error", store.SaveRegistryLogin(ctx, tx, l)
}

func (s *Server) auditLogin(ctx context.Context, r *request, app int64, l *store.RegistryLogin) {
	if l != nil {
		s.db.Audit(ctx, r.user, "", "app.registry_login", "app", app, store.Cut("host="+l.Host, 255))
	}
}

func (s *Server) listLogins(r *request, a *store.App) (*response, error) {
	all, err := store.RegistryLogins(r.Context(), s.db, "app_id = ?", a.ID)
	out := make([]pyjson.Obj, len(all))
	for i, l := range all {
		out[i] = pyjson.Obj{{K: "host", V: l.Host}, {K: "username", V: l.User}, {K: "saved_at", V: l.SavedAt.JSON()}, {K: "in_use", V: l.Host == registry.Host(a.Image)}}
	}
	return &response{status: 200, value: out}, err
}

// putLogin saves a login for the registry of the app's image, once it has read the image.
func (s *Server) putLogin(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var l registry.Login
	if e2 == nil {
		l = loginFields(m)
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, pyval.Hidden(err)
	}
	ctx := r.Context()
	was, err := s.runningApp(r, id)
	if err != nil {
		return nil, err
	}
	if err := s.loginRate(ctx, r, &l); err != nil {
		return nil, err
	}
	_, login, err := s.readImage(ctx, was.Image, was, &l)
	if err != nil {
		return nil, err
	}
	if err := s.changeApp(ctx, id, false, func(tx *store.Tx, a *store.App) (bool, error) {
		if a.Image != was.Image {
			return false, fail(409, changedMeanwhile)
		}
		return s.keepLogin(ctx, tx, a, login)
	}); err != nil {
		return nil, err
	}
	s.auditLogin(ctx, r, id, login)
	a, err := store.FindApp(ctx, s.db, "id = ?", id)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, fail(404, noApp)
	}
	return s.listLogins(r, a)
}

// deleteLogin removes a login, unless the app's image can't be pulled without it.
func (s *Server) deleteLogin(r *request, a *store.App) (*response, error) {
	if a.Status == "suspended" {
		return nil, fail(403, appSuspended)
	}
	ctx, host := r.Context(), r.params["host"]
	used := host == registry.Host(a.Image)
	if used {
		if _, err := s.work.Images.Digest(ctx, a.Image, nil); errors.Is(err, registry.ErrNoImage) {
			return nil, fail(409, "This app's image can't be pulled without this login. Switch to another image first, or replace the login.")
		} else if err != nil {
			slog.Warn("an image can't be checked", "image", a.Image, "err", err)
			return nil, fail(502, registryDown)
		}
	}
	if err := s.changeApp(ctx, a.ID, false, func(tx *store.Tx, now *store.App) (bool, error) {
		if now.Image != a.Image {
			return false, fail(409, changedMeanwhile)
		}
		ok, err := store.ForgetRegistryLogin(ctx, tx, a.ID, host)
		if err == nil && !ok {
			err = fail(404, "This app has no login for that registry.")
		}
		return used, err
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.registry_login_delete", "app", a.ID, store.Cut("host="+host, 255))
	return r.noContent()
}
